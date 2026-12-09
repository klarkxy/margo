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
	"github.com/klarkxy/margo/internal/store"
)

// RepoPulls is the fetch result for one repo.
type RepoPulls struct {
	Repo     string // lowercase owner/name
	Owner    string
	RepoName string
	Config   store.RepoConfig
	Pulls    []gh.Pull // complete open list when Err == nil && !Skipped
	Err      error
	Skipped  bool // rate-limit gate skipped it

	OldCacheText string
	UpdatedCache gh.PullsCache
}

// Result summarizes one Poll cycle. Outcome accumulates the health summary;
// the caller records apply failures into it and then calls RecordPoll.
type Result struct {
	Me        string
	Watched   map[string]bool // lowercase effective watched repos of this cycle
	Repos     []RepoPulls     // one per effective watched repo that was fetched or skipped
	Vanished  []string        // lowercase repos whose open pulls must be closed
	Unwatched []string        // lowercase repos whose open pulls leave watch scope
	Outcome   *PollOutcome
}

// FetchPulls lists the open pulls of one repo using the ETag cache.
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
	cache := gh.PullsCache{}
	var oldCacheText string
	if w.pulls != nil {
		if text, err := w.pulls.GetPullsCache(repo); err == nil && text != "" {
			oldCacheText = text
			_ = json.Unmarshal([]byte(text), &cache)
		}
	}
	pulls, updatedCache, err := ghClient.ListOpenPulls(ctx, owner, repoName, cache)
	return RepoPulls{
		Config:       repoCfg,
		Repo:         repo,
		Owner:        owner,
		RepoName:     repoName,
		OldCacheText: oldCacheText,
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

// SavePullsCache persists the updated cache of a fetch result.
func (w *Watcher) SavePullsCache(res RepoPulls) error {
	if w.pulls == nil {
		return nil
	}
	text, err := json.Marshal(res.UpdatedCache)
	if err != nil {
		return err
	}
	if string(text) == res.OldCacheText {
		return nil
	}
	return w.pulls.SavePullsCache(res.Repo, string(text))
}

// FetchAllPulls runs the parallel, rate-limit-gated pull listing over repos,
// recording skipped and failed repos into outcome. The returned slice is
// parallel to repos; fetched reports which entries are valid.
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
	blocked := make([]bool, len(repos))
	unblocked := 0
	for i, repoCfg := range repos {
		if w.AccessBlocked(repoCfg.Name) {
			blocked[i] = true
		} else {
			unblocked++
		}
	}
	if unblocked == 0 {
		return results, fetched
	}
	if len(repos) == 1 {
		for i, repoCfg := range repos {
			if blocked[i] {
				continue
			}
			if remaining, reset, ok := rateLimit(); ok && remaining < 10 && reset.After(w.now()) {
				if outcome != nil {
					outcome.Summary.SkippedRepos++
					outcome.RateLimited(reset, w.now())
				}
				results[i] = RepoPulls{Config: repoCfg, Repo: strings.ToLower(repoCfg.Name), Skipped: true}
				fetched[i] = true
				break
			}
			results[i] = w.FetchPulls(ctx, repoCfg)
			fetched[i] = true
		}
		return results, fetched
	}
	workers := maxPollConcurrency
	if unblocked < workers {
		workers = unblocked
	}
	var gateReset time.Time
	if remaining, reset, ok := rateLimit(); ok && reset.After(w.now()) {
		budget := remaining - 10
		if budget <= 0 {
			workers = 0
			gateReset = reset
		} else if budget < workers {
			workers = budget
		}
	}
	if workers > 0 {
		var nextIdx atomic.Int64
		var rateLimited atomic.Bool
		var gateOnce sync.Once
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil || rateLimited.Load() {
						return
					}
					i := int(nextIdx.Add(1) - 1)
					if i >= len(repos) {
						return
					}
					if blocked[i] {
						continue
					}
					if remaining, reset, ok := rateLimit(); ok && remaining < 10 && reset.After(w.now()) {
						gateOnce.Do(func() {
							gateReset = reset
							rateLimited.Store(true)
						})
						return
					}
					results[i] = w.FetchPulls(ctx, repos[i])
					fetched[i] = true
				}
			}()
		}
		wg.Wait()
	}
	for i := range results {
		if !fetched[i] && !blocked[i] && !gateReset.IsZero() {
			if outcome != nil {
				outcome.Summary.SkippedRepos++
				outcome.RateLimited(gateReset, w.now())
			}
			results[i].Skipped = true
			results[i].Config = repos[i]
			results[i].Repo = strings.ToLower(repos[i].Name)
			fetched[i] = true
		}
	}
	return results, fetched
}

// ClassifyOpenRepos decides which repos with open pulls are vanished (their
// pulls must be closed) or unwatched (their pulls leave watch scope). repos
// are the effective watched repos of this cycle.
func (w *Watcher) ClassifyOpenRepos(cfg store.Config, repos []store.RepoConfig, openRepos map[string]bool) (vanished, unwatched []string) {
	watched := map[string]bool{}
	for _, repoCfg := range repos {
		watched[strings.ToLower(repoCfg.Name)] = true
	}
	knownOwner := map[string]bool{}
	configuredOwners := map[string]bool{}
	for _, owner := range WatchedOwners(cfg) {
		configuredOwners[strings.ToLower(owner)] = true
	}
	w.mu.Lock()
	for owner := range configuredOwners {
		if _, ok := w.discovered[owner]; ok && w.discoveryAuthoritative[owner] {
			knownOwner[owner] = true
		}
	}
	for key := range openRepos {
		if watched[key] {
			continue
		}
		if RepoExcluded(cfg, key) {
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

// ReconcileDone clears the reconciliation hold of repos the caller finished
// handling, mirroring the legacy pendingReconcile cleanup. failed reports the
// close failures per repo; watched and openRepos describe the final state of
// the cycle.
func (w *Watcher) ReconcileDone(watched map[string]bool, openRepos map[string]bool, vanished, unwatched map[string]bool, failed map[string]error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for repo := range w.pendingReconcile {
		wasClosed := vanished[repo]
		wasUnwatched := unwatched[repo]
		if watched[repo] || !openRepos[repo] || wasUnwatched || (wasClosed && failed[repo] == nil) {
			delete(w.pendingReconcile, repo)
		}
	}
}

// Scope reports the watch scope of one repo for policy decisions.
func (w *Watcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	key := strings.ToLower(repo)
	w.mu.Lock()
	defer w.mu.Unlock()
	status := w.repoAccess[key]
	hold := w.pendingReconcile[key]
	if !hold && !status.Blocked && status.ReadPulls != gh.AccessAvailable && status.WriteReview != gh.AccessAvailable &&
		(w.vanishedPrivate[key] || !w.vanishedUnknown[key].IsZero()) {
		hold = true
	}
	return policy.RepoScope{
		Watched:     w.configuredWatchRepoLocked(cfg, repo),
		Blocked:     status.Blocked,
		Hold:        hold,
		WriteReview: status.WriteReview == gh.AccessAvailable,
	}
}
