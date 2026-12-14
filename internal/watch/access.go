package watch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

const blockedAccessInterval = time.Minute

func (w *Watcher) RepoAccess() []gh.RepoAccess {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]gh.RepoAccess, 0, len(w.repoAccess))
	for _, status := range w.repoAccess {
		out = append(out, status)
	}
	slices.SortFunc(out, func(a, b gh.RepoAccess) int {
		return strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo))
	})
	return out
}

func (w *Watcher) AccessBlocked(repo string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.repoAccess[strings.ToLower(repo)].Blocked
}

func (w *Watcher) WriteReviewAvailable(owner, repo string) bool {
	w.mu.Lock()
	status := w.repoAccess[strings.ToLower(owner+"/"+repo)]
	w.mu.Unlock()
	return status.WriteReview == gh.AccessAvailable
}

func (w *Watcher) CanWriteReview(owner, repo string) error {
	w.mu.Lock()
	status := w.repoAccess[strings.ToLower(owner+"/"+repo)]
	w.mu.Unlock()
	if !status.Blocked {
		return nil
	}
	return fmt.Errorf("%w: review access for %s is blocked; check %s", runner.ErrRefused, status.Repo, status.SettingsURL)
}

func (w *Watcher) CheckRepoAccess(ctx context.Context, cfg store.Config) []gh.RepoAccess {
	w.CheckWatchedRepoAccess(ctx, cfg, nil)
	return w.RepoAccess()
}

func (w *Watcher) CheckWatchedRepoAccess(ctx context.Context, cfg store.Config, outcome *PollOutcome) {
	ctx, err := w.startRound(ctx, cfg)
	if err != nil {
		if outcome != nil {
			outcome.OwnerFailure(err, w.now())
		}
		return
	}
	w.refreshDiscoveredRepos(ctx, cfg, outcome, w.openRepos)
	if w.ProbeAccess(ctx, cfg) {
		w.refreshDiscoveredRepos(ctx, cfg, outcome, w.openRepos)
	}
	if ctx.Err() == nil {
		w.mu.Lock()
		if w.currentLocked(checkFor(ctx)) {
			w.initialAccessProbed = true
			w.discovery.force = false
		}
		w.mu.Unlock()
	}
}

func (w *Watcher) ProbeAccess(ctx context.Context, cfg store.Config) bool {
	repos := w.EffectiveWatchRepos(cfg)
	explicitWatch := explicitlyWatchedRepos(cfg)
	confirmMissing := make(map[string]bool)
	w.mu.Lock()
	if !w.currentLocked(checkFor(ctx)) {
		w.mu.Unlock()
		return false
	}
	owners := map[string]bool{}
	for _, owner := range WatchedOwners(cfg) {
		owners[strings.ToLower(owner)] = true
		for _, repo := range w.discovered[strings.ToLower(owner)] {
			if repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled {
				confirmMissing[strings.ToLower(DiscoveredRepoName(owner, repo))] = true
			}
		}
	}
	watched := make(map[string]bool, len(repos))
	for _, repo := range repos {
		watched[strings.ToLower(repo.Name)] = true
	}
	includeVanished := func(key string, due bool) {
		if !watched[key] {
			watched[key] = true
			if due {
				repos = append(repos, store.RepoConfig{Name: key})
			}
		}
	}
	for key := range w.vanishedPrivate {
		owner, _, _ := splitRepo(key)
		if !owners[owner] {
			delete(w.vanishedPrivate, key)
		} else {
			confirmMissing[key] = true
			includeVanished(key, w.discoveryAuthoritative[owner])
		}
	}
	now := w.now()
	for key, deadline := range w.vanishedUnknown {
		owner, _, _ := splitRepo(key)
		status := w.repoAccess[key]
		if !owners[owner] {
			delete(w.vanishedUnknown, key)
		} else if w.discoveryAuthoritative[owner] && !now.Before(deadline) && !status.Blocked &&
			status.ReadPulls != gh.AccessAvailable && status.WriteReview != gh.AccessAvailable {
			if !explicitWatch[key] {
				w.holdForReconciliationLocked(key)
			}
			delete(w.vanishedUnknown, key)
		} else {
			includeVanished(key, w.discoveryAuthoritative[owner] && now.Sub(status.CheckedAt) >= blockedAccessInterval)
		}
	}
	for key := range w.repoAccess {
		if !watched[key] {
			delete(w.repoAccess, key)
		}
	}
	w.mu.Unlock()
	return w.ProbeRepoAccess(ctx, repos, confirmMissing, explicitWatch)
}

func (w *Watcher) RecheckBlockedAccess(ctx context.Context, cfg store.Config) {
	var due []store.RepoConfig
	now := w.now()
	w.mu.Lock()
	for _, status := range w.repoAccess {
		if status.Blocked && now.Sub(status.CheckedAt) >= blockedAccessInterval {
			due = append(due, store.RepoConfig{Name: status.Repo})
		}
	}
	w.mu.Unlock()
	w.ProbeRepoAccess(ctx, due, nil, explicitlyWatchedRepos(cfg))
}

func explicitlyWatchedRepos(cfg store.Config) map[string]bool {
	explicitWatch := map[string]bool{}
	resolver := NewScopeResolver(cfg)
	for _, repo := range cfg.Repos {
		if resolver.Resolve(repo.Name, RepoFacts{}).ScopeReason == "explicit_include" {
			explicitWatch[store.RepoKey(repo.Name)] = true
		}
	}
	return explicitWatch
}

func (w *Watcher) ProbeRepoAccess(ctx context.Context, repos []store.RepoConfig, confirmMissing, explicitWatch map[string]bool) bool {
	if len(repos) == 0 {
		return false
	}
	ghClient := w.GitHub()
	if ghClient == nil {
		return false
	}
	ctx = w.readContext(ctx)
	accessCheck := sync.OnceValue(func() *gh.AccessCheck {
		if check := checkFor(ctx); check != nil {
			return check
		}
		identityCtx, cancel := context.WithTimeout(ctx, w.readTimeout)
		defer cancel()
		return ghClient.NewAccessCheck(identityCtx)
	})
	var next atomic.Int64
	var discoveryInvalidated atomic.Bool
	var wg sync.WaitGroup
	for range min(len(repos), maxPollConcurrency) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(repos) {
					return
				}
				owner, repo, ok := splitRepo(repos[i].Name)
				if !ok {
					continue
				}
				key := strings.ToLower(repos[i].Name)
				now := w.now()
				w.mu.Lock()
				force := w.discovery.force
				previous := w.repoAccess[key]
				vanishedPrivate := w.vanishedPrivate[key]
				unknownUntil := w.vanishedUnknown[key]
				unknownVisibility := !unknownUntil.IsZero()
				w.mu.Unlock()
				rateLimited := func() bool {
					remaining, reset, ok := ghClient.RateLimit()
					return ok && remaining <= 10 && reset.After(now)
				}
				var check *gh.AccessCheck
				if !rateLimited() {
					check = accessCheck()
				}
				sameReviewer := check == nil || check.Reviewer() == "" || previous.Reviewer == "" ||
					strings.EqualFold(previous.Reviewer, check.Reviewer())
				wasBlocked := previous.Blocked && sameReviewer
				if wasBlocked && !force && now.Sub(previous.CheckedAt) < blockedAccessInterval {
					continue
				}
				if check == nil || rateLimited() || check.RateLimited() {
					if wasBlocked {
						previous.CheckedAt = now
						w.mu.Lock()
						if w.currentLocked(checkFor(ctx)) {
							w.repoAccess[key] = previous
						}
						w.mu.Unlock()
					} else if !sameReviewer {
						w.mu.Lock()
						if w.currentLocked(checkFor(ctx)) {
							delete(w.repoAccess, key)
						}
						w.mu.Unlock()
					}
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, w.readTimeout)
				unknownOwnerRepo := unknownVisibility && !explicitWatch[key]
				confirm := explicitWatch[key] || confirmMissing[key]
				if wasBlocked {
					confirm = !unknownOwnerRepo
				}
				status := check.Repo(probeCtx, owner, repo, now, confirm)
				cancel()
				// A rename is not authorization to read or publish at the target.
				if status.RenamedTo != "" {
					status.Blocked = true
				}
				invitationGone := unknownOwnerRepo && status.MissingWithoutInvite
				canReconcile := status.KnownPublic || status.ExcludedFromOwnerWatch || status.RenamedTo != "" ||
					(invitationGone && !now.Before(unknownUntil))
				if status.WriteReview == gh.AccessUndetermined && !status.PublicPullAccess && wasBlocked &&
					!invitationGone && !(canReconcile && (vanishedPrivate || unknownVisibility)) {
					status.Blocked = true
					if status.InviteURL == "" {
						status.InviteURL = previous.InviteURL
					}
					if status.Reviewer == "" {
						status.Reviewer = previous.Reviewer
					}
				}
				w.mu.Lock()
				if !w.currentLocked(checkFor(ctx)) {
					w.mu.Unlock()
					return
				}
				if w.repoAccess == nil {
					w.repoAccess = make(map[string]gh.RepoAccess)
				}
				w.repoAccess[key] = status
				canReview := status.ReadPulls == gh.AccessAvailable || status.WriteReview == gh.AccessAvailable
				savePrivateInvite := false
				if explicitWatch[key] && (canReconcile || canReview) {
					delete(w.pendingReconcile, key)
				} else if canReconcile && (vanishedPrivate || unknownVisibility) {
					w.holdForReconciliationLocked(key)
				}
				if canReconcile {
					delete(w.vanishedUnknown, key)
				}
				if canReconcile || status.Blocked {
					delete(w.vanishedPrivate, key)
				}
				if unknownVisibility && !canReconcile && status.KnownPrivate && status.WriteReview == gh.AccessPending {
					if w.vanishedPrivate == nil {
						w.vanishedPrivate = map[string]bool{}
					}
					w.vanishedPrivate[key] = true
					delete(w.vanishedUnknown, key)
					savePrivateInvite = true
				}
				recovered := previous.Blocked && !status.Blocked
				readableUnlistedPrivate := (vanishedPrivate || unknownVisibility) && !canReconcile && status.KnownPrivate && canReview
				if recovered || readableUnlistedPrivate {
					ownerKey := strings.ToLower(owner)
					if discovered, ok := w.discovered[ownerKey]; ok && !slices.ContainsFunc(discovered, func(repo gh.Repo) bool {
						return strings.EqualFold(DiscoveredRepoName(owner, repo), status.Repo)
					}) {
						delete(w.discoveryAt, ownerKey)
						row := w.discovery.owners[ownerKey]
						row.NextDiscoveryAt = now
						row.State = "partial"
						w.discovery.owners[ownerKey] = row
						w.discoveryAuthoritative[ownerKey] = false
						discoveryInvalidated.Store(true)
					}
				}
				w.mu.Unlock()
				var visibilityErr error
				if savePrivateInvite {
					visibilityErr = w.rememberPrivateInvitation(checkFor(ctx), owner, key)
				}
				w.logOnce("save private invitation for "+key, visibilityErr)
				if recovered || readableUnlistedPrivate {
					w.wake()
				}
			}
		})
	}
	wg.Wait()
	if discoveryInvalidated.Load() {
		ghClient.InvalidateAffiliatedRepos()
		// An access recovery after the shared source was already read must
		// not mark the stale list authoritative again. Retry on the next poll.
		check := checkFor(ctx)
		return check == nil || !check.AffiliatedRead()
	}
	return false
}

func (w *Watcher) holdForReconciliationLocked(repo string) {
	if w.pendingReconcile == nil {
		w.pendingReconcile = make(map[string]bool)
	}
	w.pendingReconcile[repo] = true
}
