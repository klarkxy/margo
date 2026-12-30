package watch

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const maxPRProbeBatch = 16

type ProbeState string

const (
	ProbeUnknown ProbeState = "unknown"
	ProbeOpen    ProbeState = "open"
	ProbeClosed  ProbeState = "closed"
)

// ProbedPR is a direct GET result. Absence from the map means not attempted.
type ProbedPR struct {
	Detail  *gh.PR
	Started time.Time
	State   ProbeState
	Reason  string
	Pull    gh.Pull
}

func ClassifyPR(key state.PRKey, pr gh.PR, err error) ProbedPR {
	if err != nil {
		reason := "read_error"
		var apiErr *gh.APIError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			reason = "timeout"
		case errors.As(err, &apiErr):
			reason = "http_" + strconv.Itoa(apiErr.Status)
		}
		return ProbedPR{State: ProbeUnknown, Reason: reason}
	}
	if !pr.Matches(key.Owner, key.Repo, key.Number) {
		return ProbedPR{State: ProbeUnknown, Reason: "identity_mismatch"}
	}
	switch pr.State {
	case "closed":
		return ProbedPR{State: ProbeClosed, Reason: "confirmed_closed", Pull: pr.Pull()}
	case "open":
		if pull := pr.Pull(); pull.ValidOpen() {
			return ProbedPR{State: ProbeOpen, Reason: "confirmed_open", Pull: pull}
		}
	}
	return ProbedPR{State: ProbeUnknown, Reason: "invalid_state"}
}

type identityPullsCache struct {
	Reviewer string `json:"reviewer"`
	gh.PullsCache
}

type scanGateKey struct{}

// WithScanGate lets the scan queue consult the same cooldowns as wire admission.
func WithScanGate(ctx context.Context, gate *policy.GitHubReadGate) context.Context {
	return context.WithValue(ctx, scanGateKey{}, gate)
}

type RepoPulls struct {
	Metrics       gh.PullMetrics
	RetryAt       time.Time
	WaitReason    string
	AttemptedAt   time.Time
	Reviewer      string
	Repo          string
	Owner         string
	RepoName      string
	Config        store.RepoConfig
	Pulls         []gh.Pull
	Err           error
	Skipped       bool
	admissionHeld bool

	OldCacheText string
	UpdatedCache gh.PullsCache
}

type Result struct {
	Me        string
	Watched   map[string]bool
	Repos     []RepoPulls
	Vanished  []string
	Unwatched []string
	Outcome   *PollOutcome
}

func (w *Watcher) FetchPulls(ctx context.Context, repoCfg store.RepoConfig) RepoPulls {
	repo := strings.ToLower(repoCfg.Name)
	owner, repoName, ok := splitRepo(repoCfg.Name)
	if !ok {
		return RepoPulls{Config: repoCfg, Repo: repo, Err: errInvalidRepoName(repoCfg.Name)}
	}
	ghClient := w.GitHub()
	if ghClient == nil {
		return RepoPulls{Config: repoCfg, Repo: repo, Owner: owner, RepoName: repoName, Err: errors.New("github client not configured")}
	}
	ctx = gh.WithReadLimits(ctx, w.pullTimeout, w.now)
	w.mu.Lock()
	reviewer := w.user
	previous := w.discovery.scans[repo]
	w.mu.Unlock()
	cache := gh.PullsCache{}
	var oldCacheText string
	if w.pulls != nil && previous.State != "blocked" {
		if text, err := w.pulls.GetPullsCache(repo); err == nil && text != "" {
			oldCacheText = text
			var saved identityPullsCache
			if json.Unmarshal([]byte(text), &saved) == nil && reviewer != "" && strings.EqualFold(saved.Reviewer, reviewer) {
				cache = saved.PullsCache
			}
		}
	}
	var metrics gh.PullMetrics
	ctx = gh.WithPullMetrics(ctx, &metrics)
	at := w.now()
	pulls, updatedCache, err := ghClient.ListOpenPulls(ctx, owner, repoName, cache)
	if metrics.Requests == 0 {
		at = time.Time{}
	}
	return RepoPulls{
		Metrics:      metrics,
		Config:       repoCfg,
		Repo:         repo,
		Owner:        owner,
		RepoName:     repoName,
		OldCacheText: oldCacheText,
		Reviewer:     reviewer,
		AttemptedAt:  at,
		Pulls:        pulls,
		UpdatedCache: updatedCache,
		Err:          err,
	}
}

func errInvalidRepoName(name string) error {
	return &invalidRepoError{name: name}
}

type invalidRepoError struct{ name string }

func (e *invalidRepoError) Error() string { return "invalid repo name " + strconv.Quote(e.name) }

// Valid rows can update individual PRs even if the list cannot prove absence.
func (res RepoPulls) ValidRows() bool {
	for _, page := range res.UpdatedCache.Pages {
		for _, p := range page.Pulls {
			if !p.ValidOpen() {
				return false
			}
		}
	}
	for _, p := range res.Pulls {
		if !p.ValidOpen() {
			return false
		}
	}
	return true
}

func (w *Watcher) SavePullsCache(res RepoPulls) error {
	if w.pulls == nil {
		return nil
	}
	if res.Err != nil || res.Skipped || !res.ValidRows() {
		return nil
	}
	w.mu.Lock()
	current := strings.EqualFold(w.user, res.Reviewer)
	w.mu.Unlock()
	if !current {
		return nil
	}
	text, err := json.Marshal(identityPullsCache{res.Reviewer, res.UpdatedCache})
	if err != nil {
		return err
	}
	if string(text) == res.OldCacheText {
		return nil
	}
	return w.pulls.SavePullsCache(res.Repo, string(text))
}

func (w *Watcher) FetchAllPulls(ctx context.Context, repos []store.RepoConfig, outcome *PollOutcome) ([]RepoPulls, []bool) {
	results := make([]RepoPulls, len(repos))
	fetched := make([]bool, len(repos))
	if len(repos) == 0 {
		return results, fetched
	}
	ghClient := w.GitHub()
	rateLimit := func() (int, time.Time, bool) {
		if ghClient == nil {
			return 0, time.Time{}, false
		}
		return ghClient.RateLimit()
	}
	var queue []int
	w.mu.Lock()
	for i, repo := range repos {
		if !w.repoAccess[store.RepoKey(repo.Name)].Blocked {
			queue = append(queue, i)
		}
	}
	slices.SortFunc(queue, func(i, j int) int {
		a, b := store.RepoKey(repos[i].Name), store.RepoKey(repos[j].Name)
		first, second := w.discovery.scans[a], w.discovery.scans[b]
		if first.lastRound != second.lastRound {
			if first.lastRound < second.lastRound {
				return -1
			}
			return 1
		}
		if cmp := first.LastAttemptAt.Compare(second.LastAttemptAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a, b)
	})
	w.mu.Unlock()
	workers := min(len(queue), maxPollConcurrency)
	if remaining, reset, ok := rateLimit(); ok && reset.After(w.now()) {
		workers = min(workers, max(0, remaining-10))
	}
	gate, _ := ctx.Value(scanGateKey{}).(*policy.GitHubReadGate)
	var host, identity string
	if gate != nil && ghClient != nil {
		host, identity = ghClient.ReadIdentity()
		// The service serializes reads per account. Dispatch in rotation order
		// instead of letting queued goroutines race for the last slot.
		workers = min(workers, 1)
	}
	status := func(repo string) policy.GitHubReadStatus {
		if gate == nil || ghClient == nil {
			return policy.GitHubReadStatus{Allowed: true}
		}
		return gate.Check(policy.GitHubReadKey{Host: host, Identity: identity, Repo: repo, Operation: "list_pulls"})
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				idx := int(next.Add(1) - 1)
				if idx >= len(queue) {
					return
				}
				if remaining, reset, ok := rateLimit(); ok && remaining <= 10 && reset.After(w.now()) {
					return
				}
				i := queue[idx]
				key := store.RepoKey(repos[i].Name)
				if st := status(key); !st.Allowed && st.Until.After(w.now()) {
					results[i] = RepoPulls{Repo: key, Config: repos[i], Skipped: true, WaitReason: st.Reason, RetryAt: st.Until}
				} else {
					results[i] = w.FetchPulls(ctx, repos[i])
				}
				fetched[i] = true
			}
		})
	}
	wg.Wait()
	remaining, reset, ok := rateLimit()
	reserved := ok && remaining <= 10 && reset.After(w.now())
	for _, i := range queue {
		res := &results[i]
		if res.Err != nil || res.Skipped {
			st := status(res.Repo)
			res.RetryAt = st.Until
			// Admission can observe the deadline and return both errors. Once
			// dispatched, the listing timed out regardless of which check won.
			held := errors.Is(res.Err, gh.ErrReadHeld)
			if errors.Is(res.Err, context.DeadlineExceeded) {
				held = res.Metrics.Requests == 0
			}
			if held {
				res.Skipped, res.WaitReason = true, st.Reason
				if res.WaitReason == "" {
					res.WaitReason = "permit"
				}
			}
			if failure, ok := gh.ReadFailureOf(res.Err); ok && failure.RetryAt.After(res.RetryAt) {
				res.RetryAt = failure.RetryAt
			}
		}
		switch {
		case gh.IsLocalRateReserve(results[i].Err):
			// A page was withheld locally. Retain the attempt for fair rotation.
			if outcome != nil {
				outcome.RecordRateError(results[i].Err, w.now())
			}
			results[i].Err = nil
			results[i].Skipped = true
			res.RetryAt = reset
		case res.Skipped:
			if errors.Is(res.Err, gh.ErrReadHeld) {
				// Only a busy permit with no HTTP attempt preserves the prior observation.
				res.admissionHeld = res.Metrics.Requests == 0 && res.WaitReason == "permit" && ctx.Err() == nil
				res.Err = nil
			}
			if outcome != nil && res.WaitReason == string(gh.ReadRateLimit) {
				outcome.RateLimited(res.RetryAt, w.now())
			}
		case !fetched[i] && reserved:
			if outcome != nil {
				outcome.RateLimited(reset, w.now())
			}
			results[i] = RepoPulls{Skipped: true, RetryAt: reset, Config: repos[i], Repo: store.RepoKey(repos[i].Name)}
			fetched[i] = true
		default:
			continue
		}
		if outcome != nil {
			outcome.Summary.SkippedRepos++
		}
	}
	return results, fetched
}

// ClassifyOpenRepos classifies inventory visibility only. Vanished is a
// reconciliation hint, never evidence that a repository or PR was closed.
func (w *Watcher) ClassifyOpenRepos(cfg store.Config, repos []store.RepoConfig, openRepos map[string]bool) (vanished, unwatched []string) {
	watched := map[string]bool{}
	for _, repoCfg := range repos {
		watched[strings.ToLower(repoCfg.Name)] = true
	}
	knownOwner := map[string]bool{}
	listed := map[string]bool{}
	configuredOwners := map[string]bool{}
	for _, owner := range WatchedOwners(cfg) {
		configuredOwners[strings.ToLower(owner)] = true
	}
	w.mu.Lock()
	for owner := range configuredOwners {
		if _, ok := w.discovered[owner]; ok && w.discoveryAuthoritative[owner] {
			knownOwner[owner] = true
			for _, repo := range w.discovered[owner] {
				listed[strings.ToLower(DiscoveredRepoName(owner, repo))] = true
			}
		}
	}
	index := store.RepoIndex(cfg)
	for key := range openRepos {
		// A configuration conflict is not proof of removal or PR closure.
		if len(index[store.RepoKey(key)]) > 1 {
			continue
		}
		if watched[key] {
			continue
		}
		// A listed fork or archive that was filtered out never vanished.
		if listed[key] || RepoExcluded(cfg, key) {
			unwatched = append(unwatched, key)
			continue
		}
		owner, _, ok := splitRepo(key)
		if ok && configuredOwners[owner] {
			if !knownOwner[owner] {
				continue
			}
			waitingForProbe := w.vanishedPrivate[key] || !w.vanishedUnknown[key].IsZero()
			if !waitingForProbe {
				vanished = append(vanished, key)
			}
			continue
		}
		unwatched = append(unwatched, key)
	}
	w.mu.Unlock()
	slices.Sort(vanished)
	slices.Sort(unwatched)
	return vanished, unwatched
}

func (w *Watcher) ReconcileDone(watched map[string]bool, openRepos map[string]bool, vanished, unwatched map[string]bool, failed map[string]error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for repo := range w.pendingReconcile {
		if failed[repo] != nil {
			continue
		}
		// A staged poll classified these repos before committing visibility.
		// Do not clear a restored hold using that speculative classification.
		owner, _, _ := splitRepo(repo)
		if openRepos[repo] && w.discovery.owners[owner].Persistence == "failed" {
			continue
		}
		inventoryMissing := vanished[repo]
		wasUnwatched := unwatched[repo]
		if watched[repo] || !openRepos[repo] || wasUnwatched || inventoryMissing {
			delete(w.pendingReconcile, repo)
		}
	}
}

func (w *Watcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	key := store.RepoKey(repo)
	w.mu.Lock()
	defer w.mu.Unlock()
	status := w.repoAccess[key]
	hold := w.pendingReconcile[key]
	if !hold && !status.Blocked && status.ReadPulls != gh.AccessAvailable && status.WriteReview != gh.AccessAvailable &&
		(w.vanishedPrivate[key] || !w.vanishedUnknown[key].IsZero()) {
		hold = true
	}
	explicit := ResolveRepoScope(cfg, repo, RepoFacts{}).ScopeReason == "explicit_include"
	return policy.RepoScope{
		AutoHoldReason: w.autoHoldForExplicitLocked(key, explicit),
		Watched:        w.configuredWatchRepoLocked(cfg, repo),
		Blocked:        status.Blocked,
		Hold:           hold,
		WriteReview:    status.WriteReview == gh.AccessAvailable,
	}
}

func (w *Watcher) ProbePRs(ctx context.Context, keys []state.PRKey) map[state.PRKey]ProbedPR {
	ctx, cancel := context.WithTimeout(w.readContext(ctx), w.probeReserve)
	defer cancel()
	if len(keys) == 0 {
		return nil
	}
	ghClient := w.GitHub()
	if ghClient == nil {
		return nil
	}
	seen := make(map[state.PRKey]bool, len(keys))
	batch := make([]state.PRKey, 0, min(len(keys), maxPRProbeBatch))
	for _, key := range keys {
		if seen[key] || w.AccessBlocked(key.FullName()) {
			continue
		}
		seen[key] = true
		batch = append(batch, key)
		if len(batch) >= maxPRProbeBatch {
			break
		}
	}
	if len(batch) == 0 {
		return nil
	}
	if remaining, reset, ok := ghClient.RateLimit(); ok && reset.After(w.now()) {
		batch = batch[:min(len(batch), max(0, remaining-10))]
	}
	workers := min(len(batch), maxPollConcurrency)
	out := make(map[state.PRKey]ProbedPR, len(batch))
	var outMu sync.Mutex
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				if remaining, reset, ok := ghClient.RateLimit(); ok && remaining <= 10 && reset.After(w.now()) {
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(batch) {
					return
				}
				key := batch[i]
				pr, err, sent := ghClient.ProbePR(ctx, key.Owner, key.Repo, key.Number)
				receivedAt := time.Now()
				if !sent {
					continue
				}
				probed := ClassifyPR(key, pr, err)
				if probed.State == ProbeOpen {
					probed.Detail, probed.Started = &pr, receivedAt
				}
				outMu.Lock()
				out[key] = probed
				outMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}
