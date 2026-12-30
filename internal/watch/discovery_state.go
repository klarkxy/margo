package watch

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

type OwnerDiscovery struct {
	Name, State, Persistence                       string
	LastAttemptAt, LastCompleteAt, NextDiscoveryAt time.Time
	Errors, Conflicts                              []string
	Primary, Affiliated                            SourceStatus
}

type SourceStatus struct {
	Pages     int
	Complete  bool
	ErrorCode string
	At        time.Time
}

type RepoScan struct {
	lastRound                    uint64
	NextRetryAt                  time.Time
	Metrics                      gh.PullMetrics
	State, ErrorCode             string
	LastAttemptAt, LastSuccessAt time.Time
	LastOpenCount                int
}

type DiscoverySnapshot struct {
	Owners                            map[string]OwnerDiscovery
	Repositories                      map[string]gh.Repo
	Invited                           map[string]bool
	InvitationError                   string
	Access                            map[string]gh.RepoAccess
	Scans                             map[string]RepoScan
	AutoHolds                         map[string]string
	LastAttemptAt, LastFullCoverageAt time.Time
}

type discoveryState struct {
	progress                                    gh.RepoProgress
	progressScope                               []string
	progressIdentity                            *gh.AccessCheck
	scanRound                                   uint64
	owners                                      map[string]OwnerDiscovery
	confirmed, invited, explicit                map[string]bool
	scans                                       map[string]RepoScan
	lastAttempt, lastFullCoverage, invitationAt time.Time
	invitationError                             string
	round                                       *gh.AccessCheck
	force                                       bool
}

func newDiscoveryState() discoveryState {
	return discoveryState{owners: map[string]OwnerDiscovery{}, confirmed: map[string]bool{}, invited: map[string]bool{}, scans: map[string]RepoScan{}}
}

func (w *Watcher) copyDiscoveryLocked() discoveryState {
	d := w.discovery
	d.owners = maps.Clone(d.owners)
	for k, row := range d.owners {
		row.Errors = slices.Clone(row.Errors)
		row.Conflicts = slices.Clone(row.Conflicts)
		d.owners[k] = row
	}
	d.scans = maps.Clone(d.scans)
	d.confirmed = maps.Clone(d.confirmed)
	d.invited = maps.Clone(d.invited)
	d.explicit = maps.Clone(d.explicit)
	return d
}

func (w *Watcher) DiscoverySnapshot() DiscoverySnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.copyDiscoveryLocked()
	out := DiscoverySnapshot{
		Owners: d.owners, Repositories: map[string]gh.Repo{},
		Invited: d.invited, InvitationError: d.invitationError,
		Access: maps.Clone(w.repoAccess), Scans: d.scans, AutoHolds: map[string]string{},
		LastAttemptAt: d.lastAttempt, LastFullCoverageAt: d.lastFullCoverage,
	}
	for owner, repos := range w.discovered {
		for _, repo := range repos {
			key := store.RepoKey(DiscoveredRepoName(owner, repo))
			out.Repositories[key] = repo
			if reason := w.autoHoldLocked(key); reason != "" {
				out.AutoHolds[key] = reason
			}
		}
	}
	for key := range d.scans {
		if reason := w.autoHoldLocked(key); reason != "" {
			out.AutoHolds[key] = reason
		}
	}
	for key, s := range w.repoAccess {
		if s.Blocked {
			out.AutoHolds[key] = string(policy.ReasonAccessBlocked)
		}
	}
	return out
}

func (w *Watcher) AutoHoldReason(repo string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.autoHoldLocked(store.RepoKey(repo))
}

const (
	ownerRefreshTTL   = time.Hour
	ownerRefreshGrace = 15 * time.Minute
)

func (w *Watcher) autoHoldLocked(key string) string {
	return w.autoHoldForExplicitLocked(key, w.discovery.explicit[key])
}

func (w *Watcher) autoHoldForExplicitLocked(key string, explicit bool) string {
	if w.repoAccess[key].Blocked {
		return string(policy.ReasonAccessBlocked)
	}
	owner, _, _ := splitRepo(key)
	d := &w.discovery
	if !explicit {
		row := d.owners[owner]
		withinGrace := !w.discoveryAt[owner].IsZero() && !row.LastCompleteAt.IsZero() && w.now().Sub(row.LastCompleteAt) < ownerRefreshTTL+ownerRefreshGrace
		expired := row.State == "complete" && !row.LastCompleteAt.IsZero() && w.now().Sub(row.LastCompleteAt) >= ownerRefreshTTL+ownerRefreshGrace
		if expired || row.State == "failed" || (row.State == "stale" && (!withinGrace || !d.confirmed[key])) || (row.State == "partial" && !d.confirmed[key]) {
			return string(policy.ReasonPartialDiscovery)
		}
		if row.Persistence == "failed" && !d.confirmed[key] {
			return string(policy.ReasonPersistenceFailed)
		}
	}
	if scan, ok := d.scans[key]; ok && scan.State != "success" {
		return string(policy.ReasonScanUnverified)
	}
	return ""
}

func (w *Watcher) InvalidateDiscovery() {
	w.mu.Lock()
	w.discovery.force = true
	w.discovery.round = nil
	clear(w.discoveryAt)
	w.discovery.invitationAt = time.Time{}
	client := w.github
	w.mu.Unlock()
	if client != nil {
		client.InvalidateAffiliatedRepos()
	}
}

func (w *Watcher) readContext(ctx context.Context) context.Context {
	return gh.WithRepoPageTimeout(gh.WithReadLimits(ctx, w.readTimeout, w.now), w.repoPageTimeout)
}

type roundKey struct{}

func checkFor(ctx context.Context) *gh.AccessCheck {
	check, _ := ctx.Value(roundKey{}).(*gh.AccessCheck)
	return check
}

func (w *Watcher) currentLocked(check *gh.AccessCheck) bool {
	return check == nil || (check == w.discovery.round && check.Valid())
}

func (w *Watcher) clearIdentityLocked() {
	if !w.staged {
		w.discovery.progress.CancelExcept(nil)
	}
	w.user = ""
	w.discovery = newDiscoveryState()
	clear(w.discovered)
	clear(w.discoveryAt)
	clear(w.discoveryAuthoritative)
	clear(w.repoAccess)
	clear(w.vanishedPrivate)
	clear(w.vanishedUnknown)
	clear(w.pendingReconcile)
	clear(w.checksCache)
	w.health = Health{}
	w.initialAccessProbed = false
}

func (w *Watcher) startRound(ctx context.Context, cfg store.Config) (context.Context, error) {
	ctx = w.readContext(ctx)
	client := w.GitHub()
	if client == nil {
		return ctx, errors.New("github client not configured")
	}
	w.mu.Lock()
	previous := w.discovery.round
	w.mu.Unlock()
	check := client.NewRoundAccessCheck(ctx, previous)
	if !check.Valid() {
		if ctx.Err() != nil {
			return ctx, ctx.Err()
		}
		w.mu.Lock()
		if previous != nil && previous == w.discovery.round && !previous.Valid() {
			w.clearIdentityLocked()
		}
		w.mu.Unlock()
		return ctx, errors.New("unable to verify GitHub identity")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if client != w.github || previous != w.discovery.round || !check.Valid() {
		return ctx, context.Canceled
	}
	if w.user != "" && !strings.EqualFold(w.user, check.Reviewer()) || previous != nil && !previous.Valid() {
		w.clearIdentityLocked()
		client.InvalidateAffiliatedRepos()
	}
	scope := append(WatchedOwners(cfg), "/"+cfg.GitHub.User)
	for _, r := range cfg.Repos {
		scope = append(scope, r.Name, string(r.EffectiveWatchMode()))
	}
	if !slices.Equal(scope, w.discovery.progressScope) || w.discovery.progressIdentity != nil && !w.discovery.progressIdentity.Valid() {
		if !w.staged {
			w.discovery.progress.CancelExcept(nil)
		}
		w.discovery.progress = nil
	}
	w.discovery.progressScope = scope
	w.user = check.Reviewer()
	w.discovery.round = check
	w.discovery.explicit = explicitlyWatchedRepos(cfg)
	w.discovery.lastAttempt = w.now()
	return context.WithValue(ctx, roundKey{}, check), nil
}

func (w *Watcher) recordScans(ctx context.Context, cfg store.Config, repos []store.RepoConfig, fetched []RepoPulls, valid []bool, outcome *PollOutcome) {
	outcome.recordDeadline(ctx)
	complete := len(repos) > 0 && len(store.ConfigIssues(cfg)) == 0 && ctx.Err() == nil && outcome.Summary.FailureKind == ""
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.currentLocked(checkFor(ctx)) {
		return
	}
	now := w.now()
	for _, o := range WatchedOwners(cfg) {
		row := w.discovery.owners[strings.ToLower(o)]
		if row.State != "complete" || row.Persistence == "failed" || !now.Before(row.NextDiscoveryAt) {
			complete = false
		}
	}
	w.discovery.scanRound++
	next := map[string]RepoScan{}
	for i, repo := range repos {
		key := store.RepoKey(repo.Name)
		scan := w.discovery.scans[key]
		res := fetched[i]
		if res.admissionHeld && !w.repoAccess[key].Blocked {
			// No new observation. Keep the previous facts without advancing coverage.
			if scan.State == "" {
				scan.State = "not_attempted"
			}
			next[key] = scan
			complete = false
			continue
		}
		scan.ErrorCode = ""
		scan.Metrics, scan.NextRetryAt = res.Metrics, res.RetryAt
		switch {
		case w.repoAccess[key].Blocked:
			scan.State = "blocked"
		case !valid[i]:
			scan.State = "not_attempted"
			outcome.Summary.SkippedRepos++
		case res.Skipped:
			switch res.WaitReason {
			case "", string(gh.ReadRateLimit):
				scan.State = "rate_limited"
			case string(gh.ReadServer):
				scan.State, scan.ErrorCode = "cooldown", "server_cooldown"
			default:
				scan.State, scan.ErrorCode = "not_attempted", "permit"
			}
		case res.Err != nil:
			scan.State = "failed"
			scan.ErrorCode = gh.ReadErrorCode(res.Err)
			if scan.ErrorCode == "rate_limited" {
				scan.State = "rate_limited"
			}
		case !res.ValidRows():
			scan.State, scan.ErrorCode = "failed", "invalid_pull"
			outcome.RepoFailure(key, errors.New("invalid open pull row"), now)
		default:
			scan.State = "success"
			scan.LastSuccessAt = now
			scan.LastOpenCount = len(res.Pulls)
			access := w.repoAccess[key]
			if access.Repo != "" {
				access.ReadPulls = gh.AccessAvailable
				w.repoAccess[key] = access
			}
		}
		if !res.AttemptedAt.IsZero() {
			scan.lastRound = w.discovery.scanRound
			scan.LastAttemptAt = res.AttemptedAt
		}
		if scan.State != "success" {
			complete = false
			if res.Metrics.Pages > 0 {
				if scan.ErrorCode == "" {
					scan.ErrorCode = scan.State
				}
				scan.ErrorCode = "partial_" + scan.ErrorCode
			}
		}
		next[key] = scan
	}
	w.discovery.scans = next
	if complete {
		w.discovery.lastFullCoverage = now
	}
}
