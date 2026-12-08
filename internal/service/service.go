package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type ReviewFunc func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error)

const defaultWorkerConcurrency = 2

type Options struct {
	DB         *store.DB
	GitHub     *gh.Client
	LoadConfig func() (store.Config, error)
	// ConfigData returns the raw config file for unknown-key warnings; it
	// defaults to the real config file only when LoadConfig is not injected.
	ConfigData  func() ([]byte, error)
	LoadForPost func() (store.Config, error)
	Review      ReviewFunc
	Pool        *review.WorkerPool
	Now         func() time.Time
	Logf        func(format string, args ...any)
	WorkerTick  time.Duration
	// Sampler samples the local resource footprint of the service process;
	// nil disables perf sampling attribution.
	Sampler *perf.Sampler
}

type Service struct {
	db           *store.DB
	github       *gh.Client
	loadConfig   func() (store.Config, error)
	configData   func() ([]byte, error)
	loadForPost  func() (store.Config, error)
	review       ReviewFunc
	pool         *review.WorkerPool
	now          func() time.Time
	logf         func(format string, args ...any)
	workerTick   time.Duration
	sampler      *perf.Sampler
	lastPriority string

	mu                     sync.Mutex
	checksCache            map[string]headChecksEntry
	checksLogged           map[string]bool
	running                map[int64]context.CancelFunc
	user                   string
	repoErr                map[string]string
	repoAccess             map[string]gh.RepoAccess
	discovered             map[string][]gh.Repo
	discoveryAt            map[string]time.Time
	discoveryAuthoritative map[string]bool
	vanishedPrivate        map[string]bool
	vanishedUnknown        map[string]time.Time
	pendingReconcile       map[string]bool
	lastPoll               time.Time
	polling                bool
	health                 Health
	wakeCh                 chan struct{}
	wg                     sync.WaitGroup
}

func New(opts Options) *Service {
	if opts.LoadConfig == nil {
		opts.LoadConfig = store.LoadConfig
		if opts.ConfigData == nil {
			opts.ConfigData = func() ([]byte, error) {
				path, err := store.ConfigPath()
				if err != nil {
					return nil, err
				}
				return os.ReadFile(path)
			}
		}
	}
	if opts.Review == nil {
		opts.Review = runner.PreparePRReview
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.WorkerTick <= 0 {
		opts.WorkerTick = 2 * time.Second
	}
	pool := opts.Pool
	if pool == nil {
		pool = review.NewWorkerPool(defaultWorkerConcurrency)
	}
	s := &Service{db: opts.DB, github: opts.GitHub, loadConfig: opts.LoadConfig, configData: opts.ConfigData, loadForPost: opts.LoadForPost, review: opts.Review, pool: pool, now: opts.Now, logf: opts.Logf, workerTick: opts.WorkerTick, sampler: opts.Sampler, running: map[int64]context.CancelFunc{}, repoErr: map[string]string{}, discovered: map[string][]gh.Repo{}, discoveryAt: map[string]time.Time{}, discoveryAuthoritative: map[string]bool{}, wakeCh: make(chan struct{}, 1)}
	s.health.Readiness = Starting
	pool.SetOnRelease(s.Wake)
	return s
}

// Pool returns the global LLM worker pool shared across all service jobs.
func (s *Service) Pool() *review.WorkerPool {
	return s.pool
}

// RunningCount returns the number of jobs currently executing.
func (s *Service) RunningCount() int {
	return s.runningCount()
}

// applyProcessPriority switches the service process priority class when the
// configured value changes. Child processes such as git inherit the lowered
// priority class automatically.
func (s *Service) applyProcessPriority(cfg store.Config) {
	priority := cfg.ProcessPriority
	if priority == "" {
		priority = "low"
	}
	if priority == s.lastPriority {
		return
	}
	if err := proc.SetLowPriority(priority == "low"); err != nil {
		s.logf("set process priority %s: %v", priority, err)
	}
	s.lastPriority = priority
	if s.sampler != nil {
		s.sampler.SetPriority(priority)
	}
}

func effectiveWorkerLimit(cfg store.Config) int {
	if cfg.Concurrency > 0 {
		return cfg.Concurrency
	}
	return defaultWorkerConcurrency
}

// Wake nudges the Run loop to execute a scheduling pass immediately without
// waiting for the next worker tick. Safe to call concurrently.
func (s *Service) Wake() {
	if s.wakeCh == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Service) settings() (store.Config, store.WatchSettings, error) {
	cfg, err := s.loadConfig()
	if err != nil {
		return cfg, store.WatchSettings{}, err
	}
	s.logUnknownConfigKeys()
	settings, err := store.ResolveWatch(cfg)
	return cfg, settings, err
}

func (s *Service) logUnknownConfigKeys() {
	if s.configData == nil {
		return
	}
	data, err := s.configData()
	if err != nil {
		return
	}
	keys, err := store.UnknownConfigKeys(data)
	if err != nil || len(keys) == 0 {
		return
	}
	sum := sha256.Sum256(data)
	for _, key := range keys {
		message := fmt.Sprintf("config: unknown key %s", key.Path)
		if key.Suggestion != "" {
			message = fmt.Sprintf("config: unknown key %s (did you mean %s?)", key.Path, key.Suggestion)
		}
		s.logOnce(fmt.Sprintf("%s-%x", message, sum[:4]), errors.New(message))
	}
}

func (s *Service) logOnce(key string, err error) {
	if err == nil {
		return
	}
	message := err.Error()
	s.mu.Lock()
	changed := s.repoErr[key] != message
	if changed {
		s.repoErr[key] = message
	}
	s.mu.Unlock()
	if changed {
		s.logf("%s: %s", key, message)
	}
}

func (s *Service) pollDue(interval time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.polling && s.now().Sub(s.lastPoll) >= interval
}

func (s *Service) beginPoll() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.polling {
		return false
	}
	s.polling = true
	return true
}

func (s *Service) endPoll() {
	s.mu.Lock()
	s.polling = false
	s.lastPoll = s.now()
	s.mu.Unlock()
}

func (s *Service) startPoll(poll func() error) {
	if !s.beginPoll() {
		return
	}
	s.wg.Go(func() {
		defer s.endPoll()
		if err := poll(); err != nil {
			s.logOnce("poll", err)
		}
	})
}

// Tick performs one scheduling pass and starts a poll when interval has elapsed.
func (s *Service) Tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	cfg, settings, err := s.settings()
	s.tickWithSettings(ctx, cfg, settings, err)
}

func (s *Service) tickWithSettings(ctx context.Context, cfg store.Config, settings store.WatchSettings, settingsErr error) {
	if ctx.Err() != nil {
		return
	}
	interval := 2 * time.Minute
	if settingsErr != nil {
		s.logOnce("settings", settingsErr)
	} else {
		interval = settings.Interval
	}
	if interval > blockedAccessInterval && len(s.blockedRepos()) > 0 && s.db.Paused() {
		interval = blockedAccessInterval
	}
	if s.pollDue(interval) {
		s.startPoll(func() error {
			if settingsErr != nil {
				return s.PollOnce(ctx)
			}
			return s.pollOnceWithSettings(ctx, cfg, settings)
		})
	}
	if settingsErr != nil {
		s.logOnce("worker", settingsErr)
		return
	}
	if err := s.workOnceWithSettings(ctx, cfg, settings); err != nil {
		s.logOnce("worker", err)
	}
}

func (s *Service) Run(ctx context.Context) error {
	readiness := Ready
	cfg, settings, err := s.settings()
	if err != nil {
		s.logOnce("settings", err)
		var recoveryConfig store.Config
		recoveryConfig.Watch.Debounce = cfg.Watch.Debounce
		if recoverySettings, rerr := store.ResolveWatch(recoveryConfig); rerr == nil {
			settings.Debounce = recoverySettings.Debounce
		} else if fallback, ferr := store.ResolveWatch(store.Config{}); ferr == nil {
			settings.Debounce = fallback.Debounce
		}
	}
	if rerr := s.db.RecoverRunningServiceJobs(settings.Debounce); rerr != nil {
		s.logf("recover running jobs: %v", rerr)
		readiness = RecoveryFailed
	}
	if err == nil {
		s.cleanupLogs(settings.Logs)
		for _, repo := range cfg.Repos {
			if repo.Path != "" {
				source.PruneWorktrees(ctx, repo.Path)
			}
		}
	}
	s.mu.Lock()
	s.health.Readiness = readiness
	s.mu.Unlock()
	if err == nil && ctx.Err() == nil {
		accessCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		var outcome pollOutcome
		s.checkWatchedRepoAccess(accessCtx, cfg, &outcome)
		cancel()
		if !s.db.Paused() {
			s.startPoll(func() error {
				return s.pollPullsWithSettings(ctx, cfg, settings, s.effectiveWatchRepos(cfg), outcome)
			})
		}
	}
	s.tickWithSettings(ctx, cfg, settings, err)
	ticker := time.NewTicker(s.workerTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return nil
		case <-ticker.C:
			s.Tick(ctx)
		case <-s.wakeCh:
			s.Tick(ctx)
		}
	}
}

func splitRepo(name string) (string, string, bool) {
	owner, repo, ok := strings.Cut(name, "/")
	return owner, repo, ok && owner != "" && repo != ""
}

func (s *Service) currentUser(ctx context.Context) (string, error) {
	s.mu.Lock()
	user := s.user
	s.mu.Unlock()
	if user != "" {
		return user, nil
	}
	if s.github == nil {
		return "", errors.New("github client not configured")
	}
	user, err := s.github.CurrentUser(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.user = user
	s.mu.Unlock()
	return user, nil
}

func (s *Service) logRepoError(repo string, err error) {
	key := strings.ToLower(repo)
	message := err.Error()
	s.mu.Lock()
	changed := s.repoErr[key] != message
	if changed {
		s.repoErr[key] = message
	}
	s.mu.Unlock()
	if changed {
		s.logf("poll %s: %s", repo, message)
	}
}

func matchWho(who, me string, pull gh.Pull) bool {
	switch who {
	case "mine":
		return strings.EqualFold(pull.Author, me)
	case "requested":
		for _, reviewer := range pull.RequestedReviewers {
			if strings.EqualFold(reviewer, me) {
				return true
			}
		}
	case "all":
		return true
	}
	return false
}

func authorAllowed(authors []string, association string) bool {
	for _, author := range authors {
		if strings.EqualFold(author, association) {
			return true
		}
	}
	return false
}

const maxPollConcurrency = 8

type polledRepoResult struct {
	repoCfg      store.RepoConfig
	repo         string
	owner        string
	repoName     string
	oldCacheText string
	pulls        []gh.Pull
	updatedCache gh.PullsCache
	err          error
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UnixMilli() == b.UnixMilli()
}

func pullUnchanged(stored, next store.Pull) bool {
	return stored.Title == next.Title &&
		stored.Author == next.Author &&
		stored.AuthorAssociation == next.AuthorAssociation &&
		stored.HTMLURL == next.HTMLURL &&
		strings.EqualFold(stored.HeadSHA, next.HeadSHA) &&
		sameTimePtr(stored.HeadSeenAt, next.HeadSeenAt) &&
		stored.Draft == next.Draft &&
		stored.Tracked == next.Tracked &&
		stored.Eligible == next.Eligible &&
		stored.State == next.State &&
		sameTimePtr(stored.UpdatedAt, next.UpdatedAt)
}

func (s *Service) fetchRepoPulls(ctx context.Context, repoCfg store.RepoConfig) polledRepoResult {
	owner, repoName, ok := splitRepo(repoCfg.Name)
	if !ok {
		return polledRepoResult{repoCfg: repoCfg, err: fmt.Errorf("invalid repo name %q", repoCfg.Name)}
	}
	repo := strings.ToLower(repoCfg.Name)
	cache := gh.PullsCache{}
	oldCacheText, err := s.db.GetPullsCache(repo)
	if err == nil && oldCacheText != "" {
		_ = json.Unmarshal([]byte(oldCacheText), &cache)
	}
	pulls, updatedCache, err := s.github.ListOpenPulls(ctx, owner, repoName, cache)
	return polledRepoResult{
		repoCfg:      repoCfg,
		repo:         repo,
		owner:        owner,
		repoName:     repoName,
		oldCacheText: oldCacheText,
		pulls:        pulls,
		updatedCache: updatedCache,
		err:          err,
	}
}

func (s *Service) applyPolledRepo(ctx context.Context, settings store.WatchSettings, me string, res polledRepoResult) error {
	if res.err != nil {
		return res.err
	}
	now := s.now()
	seen := map[int]bool{}
	for _, ghPull := range res.pulls {
		seen[ghPull.Number] = true
		stored, getErr := s.db.GetPull(res.repo, ghPull.Number)
		if getErr != nil && !errors.Is(getErr, store.ErrPullNotFound) {
			return getErr
		}
		exists := getErr == nil
		headSeen := now
		if exists && strings.EqualFold(stored.HeadSHA, ghPull.HeadSHA) && stored.HeadSeenAt != nil {
			headSeen = *stored.HeadSeenAt
		}
		matchesWho := matchWho(settings.Who, me, ghPull)
		if !matchesWho && settings.Who == "requested" && exists && stored.Tracked && s.hasPostedDraft(res.repo, ghPull.Number) {
			matchesWho = true
		}
		tracked := matchesWho || (exists && stored.Tracked)
		eligible := matchesWho && !ghPull.Draft && authorAllowed(settings.Authors, ghPull.AuthorAssociation)
		if eligible && ghPull.Locked && !s.writeReviewAvailable(res.owner, res.repoName) {
			eligible = false
		}
		updatedAt := ghPull.UpdatedAt
		pull := store.Pull{Repo: res.repo, Number: ghPull.Number, Title: ghPull.Title, Author: ghPull.Author, AuthorAssociation: ghPull.AuthorAssociation, HTMLURL: ghPull.HTMLURL, HeadSHA: ghPull.HeadSHA, HeadSeenAt: &headSeen, Draft: ghPull.Draft, Tracked: tracked, Eligible: eligible, State: "open", UpdatedAt: &updatedAt}
		replaced := false
		if !exists || !pullUnchanged(stored, pull) {
			var previous *store.Pull
			if exists {
				previous = &stored
			}
			var err error
			replaced, err = s.db.ObservePull(previous, pull, now.Add(settings.Debounce))
			if err != nil {
				return err
			}
			if replaced {
				if err := s.cancelRequestedJobs(); err != nil {
					s.logf("cancel requested jobs: %v", err)
				}
			}
		}
		if !eligible {
			_ = s.db.RequestCancelWatch(res.repo, ghPull.Number, store.CancelStop)
			if err := s.cancelRequestedJobs(); err != nil {
				s.logf("cancel requested jobs: %v", err)
			}
			_ = s.db.CancelQueuedWatchJobs(res.repo, ghPull.Number)
		}
		if eligible && now.Sub(headSeen) >= settings.Debounce && !s.db.HasDraftForHead(res.owner, res.repoName, ghPull.Number, ghPull.HeadSHA) && !s.db.HeadHandled(res.repo, ghPull.Number, ghPull.HeadSHA) {
			if !settings.WaitForChecks || s.checksAllowEnqueue(ctx, settings, res.owner, res.repoName, res.repo, ghPull.Number, ghPull.HeadSHA, headSeen, now) {
				scheduled, err := s.db.ScheduleWatch(pull, res.owner, res.repoName, now, settings.Debounce)
				if err != nil {
					return err
				}
				if scheduled {
					s.Wake()
				}
			}
		}
	}
	var closeErr error
	for _, stored := range s.db.OpenPulls(res.repo) {
		if stored.State != "open" || seen[stored.Number] {
			continue
		}
		if err := s.closePull(ctx, res.repo, res.owner, res.repoName, repoGitDir(res.repoCfg, res.owner, res.repoName), stored); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if closeErr != nil {
		return closeErr
	}
	if data, err := json.Marshal(res.updatedCache); err != nil {
		return err
	} else if newCacheText := string(data); newCacheText != res.oldCacheText {
		return s.db.SavePullsCache(res.repo, newCacheText)
	}
	return nil
}

// repoGitDir locates the clone whose refs/margo/pull refs track a watched
// repo: the configured checkout when there is one, otherwise the cached
// discovery clone when it exists.
func repoGitDir(repoCfg store.RepoConfig, owner, repoName string) string {
	if strings.TrimSpace(repoCfg.Path) != "" {
		return repoCfg.Path
	}
	cached, err := runner.CachedRepoDir(owner, repoName)
	if err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(cached, ".git")); err != nil {
		return ""
	}
	return cached
}

func (s *Service) closePull(ctx context.Context, repo, owner, repoName, gitDir string, stored store.Pull) (err error) {
	defer func() {
		if err != nil {
			s.logRepoError(repo, err)
		}
	}()
	if err := s.db.RequestCancel(repo, stored.Number, store.CancelStop); err != nil {
		return err
	}
	if err := s.db.CancelQueuedJobs(repo, stored.Number); err != nil {
		return err
	}
	if err := s.db.DiscardErrorJobs(repo, stored.Number); err != nil {
		return err
	}
	if err := s.db.MarkPRDraftsStale(owner, repoName, stored.Number); err != nil {
		return err
	}
	stored.State = "closed"
	err = s.db.UpsertPull(stored)
	if gitDir != "" {
		if cmd, err := gitx.Command(ctx, gitDir, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", stored.Number)); err == nil {
			_ = perf.Run(ctx, cmd)
		}
	}
	return err
}

func (s *Service) unwatchPull(repo string, stored store.Pull) {
	if err := s.db.RequestCancelWatch(repo, stored.Number, store.CancelStop); err != nil {
		s.logRepoError(repo, err)
		return
	}
	if err := s.db.CancelQueuedWatchJobs(repo, stored.Number); err != nil {
		s.logRepoError(repo, err)
		return
	}
	if err := s.db.DiscardErrorWatchJobs(repo, stored.Number); err != nil {
		s.logRepoError(repo, err)
		return
	}
	if stored.Eligible {
		stored.Eligible = false
		if err := s.db.UpsertPull(stored); err != nil {
			s.logRepoError(repo, err)
		}
	}
}

func repoExcluded(cfg store.Config, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, repo := range cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(repo.Name), name) && repo.EffectiveWatchMode() == store.RepoWatchExclude {
			return true
		}
	}
	return false
}

func watchedOwners(cfg store.Config) []string {
	seen := map[string]bool{}
	var owners []string
	for _, raw := range cfg.Watch.Owners {
		owner := strings.TrimSpace(raw)
		key := strings.ToLower(owner)
		if owner == "" || seen[key] {
			continue
		}
		seen[key] = true
		owners = append(owners, owner)
	}
	return owners
}

func (s *Service) refreshDiscoveredRepos(ctx context.Context, cfg store.Config, outcome *pollOutcome) {
	openRepoNames := sync.OnceValues(func() (map[string][]string, error) {
		if outcome != nil && outcome.openPullsErr != nil {
			return nil, outcome.openPullsErr
		}
		pulls, err := s.db.AllOpenPulls()
		if err != nil {
			return nil, err
		}
		byOwner := map[string][]string{}
		for _, pull := range pulls {
			name := strings.ToLower(pull.Repo)
			if owner, _, ok := splitRepo(name); ok {
				byOwner[owner] = append(byOwner[owner], name)
			}
		}
		return byOwner, nil
	})
	for _, owner := range watchedOwners(cfg) {
		key := strings.ToLower(owner)
		s.mu.Lock()
		last := s.discoveryAt[key]
		due := last.IsZero() || s.now().Sub(last) >= time.Hour
		wasAuthoritative := s.discoveryAuthoritative[key]
		s.mu.Unlock()
		if !due {
			continue
		}
		repos, authoritative, err := s.github.ListOwnerRepos(ctx, owner)
		if err != nil {
			s.logOnce("discover "+owner, err)
			if outcome != nil {
				outcome.ownerFailure(err, s.now())
			}
			continue
		}
		if authoritative && s.db != nil {
			byOwner, err := openRepoNames()
			if err != nil {
				s.logOnce("read open pulls for "+owner, err)
				if outcome != nil {
					outcome.openPullsErr = err
					outcome.summary.FailureKind = "open_pulls"
				}
				continue
			}
			if err := s.recordOwnerVisibility(owner, repos, byOwner[key], wasAuthoritative); err != nil {
				s.logOnce("save owner visibility for "+owner, err)
				if outcome != nil {
					outcome.ownerFailure(err, s.now())
				}
				continue
			}
		}
		s.mu.Lock()
		s.discoveryAt[key] = s.now()
		s.discovered[key] = repos
		s.discoveryAuthoritative[key] = authoritative
		s.mu.Unlock()
	}
}

const unknownVisibilityGrace = 10 * time.Minute

func (s *Service) recordOwnerVisibility(owner string, repos []gh.Repo, openRepos []string, wasAuthoritative bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, err := s.db.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	now := s.now()
	seen := make(map[string]bool, len(repos))
	private := map[string]bool{}
	for _, repo := range repos {
		name := strings.ToLower(discoveredRepoName(owner, repo))
		seen[name] = true
		if name != "" && repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled {
			private[name] = true
		}
	}
	known := map[string]bool{}
	for _, repo := range s.discovered[strings.ToLower(owner)] {
		name := strings.ToLower(discoveredRepoName(owner, repo))
		if name != "" {
			known[name] = repo.Private && !repo.Fork && !repo.Archived && !repo.Disabled
		}
	}
	if prior != nil {
		for _, name := range prior.Private {
			known[name] = true
		}
	}
	missingPrivate := map[string]bool{}
	next := store.OwnerWatchSnapshot{UnknownUntil: map[string]time.Time{}}
	for _, name := range openRepos {
		if seen[name] || s.pendingReconcile[name] {
			continue
		}
		if known[name] || s.vanishedPrivate[name] {
			private[name], missingPrivate[name] = true, true
			continue
		}
		if _, knownVisibility := known[name]; knownVisibility {
			continue
		}
		deadline := s.vanishedUnknown[name]
		if deadline.IsZero() {
			if prior != nil {
				deadline = prior.UnknownUntil[name]
			} else if !wasAuthoritative {
				deadline = now.Add(unknownVisibilityGrace)
			}
		}
		if deadline.After(now) {
			next.UnknownUntil[name] = deadline
		}
	}
	for name := range private {
		next.Private = append(next.Private, name)
	}
	slices.Sort(next.Private)
	if err := s.db.SaveOwnerWatchSnapshot(owner, next); err != nil {
		return err
	}
	if s.vanishedPrivate == nil {
		s.vanishedPrivate = map[string]bool{}
	}
	if s.vanishedUnknown == nil {
		s.vanishedUnknown = map[string]time.Time{}
	}
	for name := range seen {
		delete(s.vanishedPrivate, name)
		delete(s.vanishedUnknown, name)
	}
	for _, repo := range repos {
		if !repo.Fork && !repo.Archived && !repo.Disabled {
			delete(s.pendingReconcile, strings.ToLower(discoveredRepoName(owner, repo)))
		}
	}
	for name := range missingPrivate {
		if !s.vanishedPrivate[name] && !s.repoAccess[name].Blocked {
			delete(s.repoAccess, name)
		}
		s.vanishedPrivate[name] = true
		delete(s.vanishedUnknown, name)
	}
	for name, deadline := range next.UnknownUntil {
		s.vanishedUnknown[name] = deadline
	}
	return nil
}

func (s *Service) rememberPrivateInvitationLocked(owner, name string) error {
	if s.db == nil {
		return nil
	}
	snapshot, err := s.db.LoadOwnerWatchSnapshot(owner)
	if err != nil {
		return err
	}
	if snapshot == nil {
		snapshot = &store.OwnerWatchSnapshot{}
	}
	if !slices.Contains(snapshot.Private, name) {
		snapshot.Private = append(snapshot.Private, name)
		slices.Sort(snapshot.Private)
	}
	delete(snapshot.UnknownUntil, name)
	return s.db.SaveOwnerWatchSnapshot(owner, *snapshot)
}

func discoveredRepoName(owner string, repo gh.Repo) string {
	if repo.FullName == "" && repo.Name != "" {
		return owner + "/" + repo.Name
	}
	return repo.FullName
}

func (s *Service) effectiveWatchRepos(cfg store.Config) []store.RepoConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveWatchReposLocked(cfg)
}

func (s *Service) WatchedRepoNames(cfg store.Config) []string {
	repos := s.effectiveWatchRepos(cfg)
	names := make([]string, 0, len(repos))
	for _, repo := range repos {
		names = append(names, repo.Name)
	}
	slices.Sort(names)
	return names
}

func (s *Service) effectiveWatchReposLocked(cfg store.Config) []store.RepoConfig {
	explicit := map[string]store.RepoConfig{}
	excluded := map[string]bool{}
	for _, repo := range cfg.Repos {
		name := strings.TrimSpace(repo.Name)
		if name == "" {
			continue
		}
		if repo.EffectiveWatchMode() == store.RepoWatchExclude {
			excluded[strings.ToLower(name)] = true
		}
	}
	out := make([]store.RepoConfig, 0, len(cfg.Repos))
	seen := map[string]bool{}
	for _, repo := range cfg.Repos {
		name := strings.TrimSpace(repo.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if excluded[key] {
			continue
		}
		switch repo.EffectiveWatchMode() {
		case store.RepoWatchInclude:
			if seen[key] {
				continue
			}
			repo.Watch = true
			seen[key] = true
			out = append(out, repo)
		default:
			explicit[key] = repo
		}
	}
	for _, owner := range watchedOwners(cfg) {
		listed := map[string]bool{}
		for _, repo := range s.discovered[strings.ToLower(owner)] {
			fullName := discoveredRepoName(owner, repo)
			key := strings.ToLower(fullName)
			listed[key] = true
			if repo.Fork || repo.Archived || repo.Disabled {
				continue
			}
			if fullName == "" || seen[key] || excluded[key] {
				continue
			}
			seen[key] = true
			entry := store.RepoConfig{Name: fullName, Watch: true}
			if configured, ok := explicit[key]; ok {
				entry = configured
				entry.Watch = true
			}
			out = append(out, entry)
		}
		// Owner listings only prove visibility, not deletion.
		for key, status := range s.repoAccess {
			repoOwner, _, ok := splitRepo(key)
			if !ok || !status.Blocked || !strings.EqualFold(repoOwner, owner) || listed[key] || seen[key] || excluded[key] ||
				status.RenamedTo != "" || status.ExcludedFromOwnerWatch || !s.vanishedUnknown[key].IsZero() {
				continue
			}
			entry := store.RepoConfig{Name: status.Repo, Watch: true}
			if configured, ok := explicit[key]; ok {
				entry = configured
				entry.Watch = true
			}
			seen[key] = true
			out = append(out, entry)
		}
	}
	return out
}

func (s *Service) PollOnce(ctx context.Context) error {
	cfg, settings, err := s.settings()
	if err != nil {
		if !s.db.Paused() && !errors.Is(err, context.Canceled) {
			s.recordPoll(ctx, pollOutcome{summary: PollSummary{FailureKind: "settings"}})
		}
		return err
	}
	return s.pollOnceWithSettings(ctx, cfg, settings)
}

func (s *Service) pollOnceWithSettings(ctx context.Context, cfg store.Config, settings store.WatchSettings) error {
	if s.db.Paused() {
		s.recheckBlockedAccess(ctx, cfg)
		return nil
	}
	var outcome pollOutcome
	s.refreshDiscoveredRepos(ctx, cfg, &outcome)
	if s.checkRepoAccess(ctx, cfg) {
		s.refreshDiscoveredRepos(ctx, cfg, &outcome)
	}
	return s.pollPullsWithSettings(ctx, cfg, settings, s.effectiveWatchRepos(cfg), outcome)
}

func (s *Service) pollPullsWithSettings(ctx context.Context, cfg store.Config, settings store.WatchSettings, repos []store.RepoConfig, outcome pollOutcome) error {
	if s.db.Paused() {
		return nil
	}
	defer func() { s.recordPoll(ctx, outcome) }()
	me, err := s.currentUser(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			outcome.cancelled = true
		} else {
			if outcome.summary.FailureKind == "" {
				outcome.summary.FailureKind = "identity"
			}
			outcome.recordRateError(err, s.now())
		}
		return err
	}
	if len(repos) <= 1 {
		for _, repoCfg := range repos {
			if s.accessBlocked(repoCfg.Name) {
				continue
			}
			if remaining, reset, ok := s.github.RateLimit(); ok && remaining < 10 && reset.After(s.now()) {
				outcome.summary.SkippedRepos++
				outcome.rateLimited(reset, s.now())
				break
			}
			if err := s.applyPolledRepo(ctx, settings, me, s.fetchRepoPulls(ctx, repoCfg)); err != nil {
				s.logRepoError(repoCfg.Name, err)
				outcome.repoFailure(repoCfg.Name, err, s.now())
			}
		}
	} else {
		results := make([]polledRepoResult, len(repos))
		fetched := make([]bool, len(repos))
		workers := maxPollConcurrency
		if len(repos) < workers {
			workers = len(repos)
		}
		var gateReset time.Time
		if remaining, reset, ok := s.github.RateLimit(); ok && reset.After(s.now()) {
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
						if remaining, reset, ok := s.github.RateLimit(); ok && remaining < 10 && reset.After(s.now()) {
							gateOnce.Do(func() {
								gateReset = reset
								rateLimited.Store(true)
							})
							return
						}
						i := int(nextIdx.Add(1) - 1)
						if i >= len(repos) {
							return
						}
						if s.accessBlocked(repos[i].Name) {
							continue
						}
						results[i] = s.fetchRepoPulls(ctx, repos[i])
						fetched[i] = true
					}
				}()
			}
			wg.Wait()
		}
		for i, res := range results {
			if !fetched[i] {
				if !gateReset.IsZero() {
					outcome.summary.SkippedRepos++
					outcome.rateLimited(gateReset, s.now())
				}
				continue
			}
			if err := s.applyPolledRepo(ctx, settings, me, res); err != nil {
				s.logRepoError(repos[i].Name, err)
				outcome.repoFailure(repos[i].Name, err, s.now())
			}
		}
	}
	if outcome.openPullsErr == nil {
		failed, err := s.reconcileVanishedRepos(ctx, repos, cfg)
		if err != nil {
			s.logOnce("reconcile open pulls", err)
			outcome.summary.FailureKind = "open_pulls"
		}
		for repo, err := range failed {
			outcome.repoFailure(repo, err, s.now())
		}
	}
	return nil
}

// reconcileVanishedRepos closes pulls whose repos are no longer watched, for
// example after a rename, archival or deletion dropped them from discovery.
// Without this their rows would stay open in the tray forever and re-enter
// as duplicates under the new name.
func (s *Service) reconcileVanishedRepos(ctx context.Context, repos []store.RepoConfig, cfg store.Config) (map[string]error, error) {
	pulls, err := s.db.AllOpenPulls()
	if err != nil {
		return nil, err
	}
	watched := map[string]bool{}
	byName := map[string]store.RepoConfig{}
	for _, repoCfg := range repos {
		key := strings.ToLower(repoCfg.Name)
		watched[key] = true
		byName[key] = repoCfg
	}
	knownOwner := map[string]bool{}
	configuredOwners := map[string]bool{}
	for _, owner := range watchedOwners(cfg) {
		configuredOwners[strings.ToLower(owner)] = true
	}
	s.mu.Lock()
	for owner := range configuredOwners {
		if _, ok := s.discovered[owner]; ok && s.discoveryAuthoritative[owner] {
			knownOwner[owner] = true
		}
	}
	s.mu.Unlock()
	vanished := map[string][]store.Pull{}
	unwatched := map[string][]store.Pull{}
	open := map[string]bool{}
	for _, pull := range pulls {
		key := strings.ToLower(pull.Repo)
		if pull.State != "open" {
			continue
		}
		open[key] = true
		if watched[key] {
			continue
		}
		if repoExcluded(cfg, pull.Repo) {
			unwatched[key] = append(unwatched[key], pull)
			continue
		}
		owner, _, ok := splitRepo(key)
		if ok && configuredOwners[owner] {
			if !knownOwner[owner] {
				continue
			}
			s.mu.Lock()
			waitingForProbe := s.vanishedPrivate[key] || !s.vanishedUnknown[key].IsZero()
			s.mu.Unlock()
			if !waitingForProbe {
				vanished[key] = append(vanished[key], pull)
			}
			continue
		}
		unwatched[key] = append(unwatched[key], pull)
	}
	var failed map[string]error
	for repo, pulls := range vanished {
		owner, repoName, ok := splitRepo(repo)
		if !ok {
			continue
		}
		gitDir := repoGitDir(byName[repo], owner, repoName)
		for _, stored := range pulls {
			if err := s.closePull(ctx, repo, owner, repoName, gitDir, stored); err != nil {
				if failed == nil {
					failed = make(map[string]error)
				}
				failed[repo] = err
			}
		}
	}
	for repo, pulls := range unwatched {
		for _, stored := range pulls {
			s.unwatchPull(repo, stored)
		}
	}
	if len(vanished) > 0 || len(unwatched) > 0 {
		if err := s.cancelRequestedJobs(); err != nil {
			s.logf("cancel requested jobs: %v", err)
		}
	}
	s.mu.Lock()
	for repo := range s.pendingReconcile {
		_, wasClosed := vanished[repo]
		_, wasUnwatched := unwatched[repo]
		if watched[repo] || !open[repo] || wasUnwatched || (wasClosed && failed[repo] == nil) {
			delete(s.pendingReconcile, repo)
		}
	}
	s.mu.Unlock()
	return failed, nil
}

type jobTracker struct {
	db  *store.DB
	job int64
}

func (t jobTracker) Stage(stage string) { _ = t.db.UpdateJob(t.job, store.JobUpdate{Stage: &stage}) }
func (t jobTracker) Head(head string)   { _ = t.db.UpdateJob(t.job, store.JobUpdate{HeadSHA: &head}) }

func transient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, review.ErrReviewTimeout) {
		return false
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr.Retryable() {
		return true
	}
	var closed *llm.StreamClosedError
	if errors.As(err, &closed) {
		return true
	}
	var idle *llm.StreamIdleError
	if errors.As(err, &idle) {
		return true
	}
	return gh.IsTransient(err)
}

func (s *Service) cleanupLogs(settings store.LogSettings) {
	store.CleanupLogs(s.now(), settings)
}

func (s *Service) runningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

func (s *Service) cancelRequestedJobs() error {
	s.mu.Lock()
	jobs := make([]struct {
		id     int64
		cancel context.CancelFunc
	}, 0, len(s.running))
	for id, cancel := range s.running {
		jobs = append(jobs, struct {
			id     int64
			cancel context.CancelFunc
		}{id, cancel})
	}
	s.mu.Unlock()
	var errs []error
	for _, job := range jobs {
		stored, err := s.db.GetJob(job.id)
		if err != nil {
			errs = append(errs, err)
		} else if stored.CancelRequested != 0 {
			job.cancel()
		}
	}
	return errors.Join(errs...)
}

func (s *Service) WorkOnce(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cfg, settings, err := s.settings()
	if err != nil {
		return err
	}
	return s.workOnceWithSettings(ctx, cfg, settings)
}

func (s *Service) workOnceWithSettings(ctx context.Context, cfg store.Config, settings store.WatchSettings) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	workerLimit := effectiveWorkerLimit(cfg)
	s.pool.Resize(workerLimit)
	s.applyProcessPriority(cfg)
	maxActive := settings.MaxJobs
	now := s.now()
	if err := s.db.ExpireDirectJobs(now.Add(-store.DirectJobHeartbeatTimeout)); err != nil {
		return err
	}
	if err := s.cancelRequestedJobs(); err != nil {
		return err
	}
	for s.runningCount() < maxActive {
		jobParent, closeLane, admitted := s.pool.Admit(ctx)
		if !admitted {
			break
		}
		job, ok, err := s.db.ClaimServiceJob(now, settings, s.unclaimableRepos()...)
		if err != nil {
			closeLane()
			return err
		}
		if !ok {
			closeLane()
			break
		}
		if job.Kind == store.JobKindWatch {
			reason, scopeErr := s.watchJobOutOfScopeReason(ctx, cfg, settings, job)
			if scopeErr != nil {
				next := s.now().Add(backoff(job.Attempts))
				_, _ = s.db.RequeueJob(job.ID, &next, job.Attempts, "")
				closeLane()
				return scopeErr
			}
			if reason != "" {
				if finishErr := s.db.CancelUnstartedJob(job.ID, reason); finishErr != nil {
					s.logf("cancel out-of-scope watch job %d: %v", job.ID, finishErr)
				}
				closeLane()
				continue
			}
		}
		s.startJob(ctx, jobParent, closeLane, cfg, settings, job)
	}
	return nil
}

func backoff(attempts int) time.Duration {
	switch attempts {
	case 0:
		return time.Minute
	case 1:
		return 2 * time.Minute
	default:
		return 4 * time.Minute
	}
}

// logLineWriter forwards lines written to a job's stderr into the service
// log, so warnings that CLI runs print to the terminal are not lost for
// service jobs.
type logLineWriter struct {
	logf func(format string, args ...any)
	tag  string
	mu   sync.Mutex
	buf  []byte
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
		if line != "" {
			w.logf("%s: %s", w.tag, line)
		}
	}
	return len(p), nil
}

func (s *Service) configuredWatchRepo(cfg store.Config, name string) bool {
	owner, _, ok := splitRepo(name)
	if !ok {
		return false
	}
	if repoExcluded(cfg, name) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, repo := range s.effectiveWatchReposLocked(cfg) {
		if strings.EqualFold(repo.Name, name) {
			return true
		}
	}
	// A recovered watch job can predate discovery in this process, or belong
	// to a private repository whose access probe confirmed it is still alive
	// even when owner listings omitted it.
	repoKey := strings.ToLower(name)
	for _, watched := range watchedOwners(cfg) {
		if !strings.EqualFold(watched, owner) {
			continue
		}
		key := strings.ToLower(watched)
		if s.discoveryAuthoritative[key] {
			if s.vanishedPrivate[repoKey] || !s.vanishedUnknown[repoKey].IsZero() {
				return true
			}
			if status, ok := s.repoAccess[repoKey]; ok &&
				!status.ExcludedFromOwnerWatch &&
				status.RenamedTo == "" &&
				status.WriteReview == gh.AccessAvailable {
				return true
			}
			return false
		}
		for _, repo := range s.discovered[key] {
			if strings.EqualFold(discoveredRepoName(watched, repo), name) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Service) hasPostedDraft(repo string, number int) bool {
	owner, repoName, ok := splitRepo(repo)
	if !ok {
		return false
	}
	_, posted, err := s.db.LatestPostedDraft(owner, repoName, number)
	return err == nil && posted
}

func (s *Service) cachedPull(repo string, number int) (gh.Pull, bool, error) {
	raw, err := s.db.GetPullsCache(repo)
	if err != nil {
		return gh.Pull{}, false, err
	}
	if raw == "" {
		return gh.Pull{}, false, nil
	}
	var cache gh.PullsCache
	if err := json.Unmarshal([]byte(raw), &cache); err != nil {
		return gh.Pull{}, false, nil
	}
	for _, page := range cache.Pages {
		for _, p := range page.Pulls {
			if p.Number == number {
				return p, true, nil
			}
		}
	}
	return gh.Pull{}, false, nil
}

func (s *Service) watchJobOutOfScopeReason(ctx context.Context, cfg store.Config, settings store.WatchSettings, job store.Job) (string, error) {
	if !s.configuredWatchRepo(cfg, job.Repo) {
		return "watch scope changed: repository is not watched", nil
	}
	pull, err := s.db.GetPull(job.Repo, job.Number)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrPullNotFound) {
			return "watch scope changed: pull request record not found", nil
		}
		return "", err
	}
	if pull.State != "open" {
		return "watch scope changed: pull request is not open", nil
	}
	if pull.Draft {
		return "watch scope changed: pull request is draft", nil
	}
	if !pull.Eligible {
		return "watch scope changed: pull request is no longer eligible", nil
	}
	if !authorAllowed(settings.Authors, pull.AuthorAssociation) {
		return "watch scope changed: author association is not allowed", nil
	}
	switch settings.Who {
	case "mine":
		me, err := s.currentUser(ctx)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(pull.Author, me) {
			return "watch scope changed: pull request does not match watch.who", nil
		}
	case "requested":
		if pull.Tracked && s.hasPostedDraft(job.Repo, job.Number) {
			return "", nil
		}
		me, err := s.currentUser(ctx)
		if err != nil {
			return "", err
		}
		cached, ok, err := s.cachedPull(job.Repo, job.Number)
		if err != nil {
			return "", err
		}
		if !ok || !matchWho(settings.Who, me, cached) {
			return "watch scope changed: pull request does not match watch.who", nil
		}
	}
	return "", nil
}

func (s *Service) autoPostDraft(ctx context.Context, job store.Job, draftID string) store.JobPublication {
	outcome := store.JobPublication{PublishStatus: store.JobPublishNone}
	if job.Kind != store.JobKindWatch || draftID == "" {
		return outcome
	}
	cfg, err := s.loadConfig()
	if err == nil && s.loadForPost != nil {
		if !cfg.Watch.AutoPost || !s.configuredWatchRepo(cfg, job.Repo) {
			return outcome
		}
		cfg, err = s.loadForPost()
	}
	if err != nil {
		outcome.PublishStatus = store.JobPublishFailed
		outcome.PublishError = llm.SanitizeErrorText(fmt.Sprintf("load config: %v", err))
		outcome.PublishWarnings = []string{fmt.Sprintf("After fixing the configuration, post the draft with: margo post %s", draftID)}
		s.logf("auto-post %s#%d draft %s: %s", job.Repo, job.Number, draftID, outcome.PublishError)
		return outcome
	}
	if !cfg.Watch.AutoPost || !s.configuredWatchRepo(cfg, job.Repo) {
		return outcome
	}
	settings, serr := store.ResolveWatch(cfg)
	if serr != nil {
		outcome.PublishStatus = store.JobPublishFailed
		outcome.PublishError = llm.SanitizeErrorText(fmt.Sprintf("resolve watch settings: %v", serr))
		outcome.PublishWarnings = []string{fmt.Sprintf("After fixing the configuration, post the draft with: margo post %s", draftID)}
		s.logf("auto-post %s#%d draft %s: %s", job.Repo, job.Number, draftID, outcome.PublishError)
		return outcome
	}
	reason, scopeErr := s.watchJobOutOfScopeReason(ctx, cfg, settings, job)
	if scopeErr != nil {
		outcome.PublishStatus = store.JobPublishFailed
		outcome.PublishError = llm.SanitizeErrorText(fmt.Sprintf("check watch scope: %v", scopeErr))
		outcome.PublishWarnings = []string{fmt.Sprintf("After fixing the issue, post the draft with: margo post %s", draftID)}
		s.logf("auto-post %s#%d draft %s: %s", job.Repo, job.Number, draftID, outcome.PublishError)
		return outcome
	}
	if reason != "" {
		return outcome
	}
	postCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	posted, err := runner.Post(postCtx, runner.Deps{Config: cfg, Ledger: s.db, GitHub: s.github, SkipDraft: true, CanWriteReview: s.CanWriteReview, WriteReviewAvailable: s.writeReviewAvailable}, draftID, nil, func(store.Draft, string) bool { return true })
	if errors.Is(err, runner.ErrDraftPR) {
		return outcome
	}
	outcome.PublishStatus = store.JobPublishPosted
	outcome.PublishWarnings = posted.Warnings
	if err != nil {
		outcome.PublishStatus = store.JobPublishFailed
		outcome.PublishError = llm.SanitizeErrorText(err.Error())
		var pending *store.PublishPendingError
		if errors.As(err, &pending) {
			outcome.PublishWarnings = append(outcome.PublishWarnings, "To reconcile without reposting the review, run: "+pending.Command())
		} else if posted.ReviewAttempted && !errors.Is(err, runner.ErrRefused) {
			outcome.PublishWarnings = append(outcome.PublishWarnings, fmt.Sprintf("The review may already be on GitHub. Check the PR first; if the review is absent and the draft is still open, retry with: margo post %s", draftID))
		} else if !errors.Is(err, runner.ErrRefused) && !errors.Is(err, runner.ErrUsage) {
			outcome.PublishWarnings = append(outcome.PublishWarnings, fmt.Sprintf("If the draft is still open, retry with: margo post %s", draftID))
		}
		s.logf("auto-post %s#%d draft %s: %s", job.Repo, job.Number, draftID, outcome.PublishError)
	} else if posted.ReviewID == 0 {
		outcome.PublishStatus = store.JobPublishFailed
	}
	return outcome
}

func (s *Service) startJob(parent, jobParent context.Context, closeLane func(), cfg store.Config, settings store.WatchSettings, job store.Job) {
	pj := &perf.Job{}
	untrack := s.sampler.Track(pj)
	jobCtx, cancel := context.WithTimeout(perf.WithJob(jobParent, pj), settings.JobTimeout)
	s.mu.Lock()
	s.running[job.ID] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		wakeAfterExit := false
		defer func() {
			s.mu.Lock()
			delete(s.running, job.ID)
			s.mu.Unlock()
			if closeLane != nil {
				closeLane()
			}
			if wakeAfterExit {
				s.Wake()
			}
			s.cleanupLogs(settings.Logs)
		}()
		stopHeartbeat := make(chan struct{})
		heartbeatDone := make(chan struct{})
		go func() {
			defer close(heartbeatDone)
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					_ = s.db.HeartbeatJob(job.ID)
				case <-stopHeartbeat:
					return
				}
			}
		}()
		defer func() {
			close(stopHeartbeat)
			<-heartbeatDone
		}()
		owner, repoName, _ := splitRepo(job.Repo)
		request := struct {
			Model     string `json:"model"`
			Effort    string `json:"effort"`
			Plan      string `json:"plan"`
			Timeout   string `json:"timeout"`
			Full      bool   `json:"full"`
			Intensity string `json:"intensity"`
		}{}
		if job.Request != "" {
			_ = json.Unmarshal([]byte(job.Request), &request)
		}
		result, err := s.review(jobCtx, runner.Deps{Config: cfg, Ledger: s.db, GitHub: s.github, Pool: s.pool, Tracker: jobTracker{db: s.db, job: job.ID}, Stderr: &logLineWriter{logf: s.logf, tag: fmt.Sprintf("job %d", job.ID)}}, runner.PRRequest{Owner: owner, Repo: repoName, Number: job.Number, Model: request.Model, Effort: request.Effort, Plan: request.Plan, Timeout: request.Timeout, Full: request.Full, Intensity: request.Intensity})
		update := store.JobUpdate{}
		if result.Model != "" {
			update.Model = &result.Model
		}
		if result.ModelSource != "" {
			update.ModelSource = &result.ModelSource
		}
		if result.Review.LogDir != "" {
			if job.LogDir == "" || job.LogDir == result.Review.LogDir {
				update.LogDir = &result.Review.LogDir
			} else if mergeErr := mergePriorUsageFile(job.LogDir, result.Review.LogDir, result.Review.Usage); mergeErr != nil {
				s.logf("job %d: merge prior usage %s -> %s: %v", job.ID, job.LogDir, result.Review.LogDir, mergeErr)
			} else {
				update.LogDir = &result.Review.LogDir
			}
		}
		outcome := store.JobOutcome{Update: update, Publication: store.JobPublication{PublishStatus: store.JobPublishNone}}
		switch {
		case err == nil:
			outcome.Status = store.JobStatusDone
			if result.Draft.HeadSHA != "" || result.Draft.ID != "" {
				outcome.Draft = &result.Draft
				outcome.AutoPost = cfg.Watch.AutoPost && job.Kind == store.JobKindWatch
			}
		case errors.Is(err, context.Canceled) && parent.Err() != nil:
			outcome.Retry, outcome.Attempts, outcome.Error = true, job.Attempts, llm.SanitizeErrorText(err.Error())
		case jobCtx.Err() == context.DeadlineExceeded:
			outcome.Status, outcome.Error = store.JobStatusError, fmt.Sprintf("job timed out after %s", settings.JobTimeout)
		case transient(err) && job.Attempts < 3:
			notBefore := s.now().Add(backoff(job.Attempts))
			outcome.Retry, outcome.Attempts, outcome.NotBefore, outcome.Error = true, job.Attempts+1, &notBefore, llm.SanitizeErrorText(err.Error())
		default:
			outcome.Status, outcome.Error = store.JobStatusError, llm.SanitizeErrorText(err.Error())
		}
		usageDir := job.LogDir
		if update.LogDir != nil {
			usageDir = *update.LogDir
		}
		if usage, ok := readJobUsageOutcome(usageDir); ok {
			outcome.Usage, outcome.UsageRecorded = usage, true
		}
		untrack()
		summary := pj.Summary()
		outcome.Perf = store.JobPerf{
			Subprocs:     summary.Subprocs,
			SubprocCPUMs: summary.SubprocCPU.Milliseconds(),
			PeakSubprocs: summary.PeakSubprocs,
			ToolCalls:    summary.ToolCalls,
			ToolMs:       summary.ToolTime.Milliseconds(),
			Samples:      summary.Samples,
			SysCPUSum:    summary.SystemCPUSum,
			SysCPUPeak:   summary.SystemCPUPeak,
			MargoCPUPeak: summary.MargoCPUPeak,
		}
		outcome.PerfRecorded = true
		var status string
		var resolveErr error
		if job.Kind == store.JobKindDirect {
			resolveErr = s.db.ResolveDirectJob(job.ID, outcome)
		} else {
			status, resolveErr = s.db.ResolveServiceJob(job.ID, outcome, settings.Debounce)
		}
		if resolveErr != nil {
			s.logf("resolve job %d: %v (running jobs are recovered on restart)", job.ID, resolveErr)
			return
		}
		if status == store.JobStatusRunning {
			publication := s.autoPostDraft(jobCtx, job, result.Draft.ID)
			interrupted := parent.Err() != nil && publication.PublishStatus != store.JobPublishPosted
			if err := s.db.FinishServiceAutoPost(job.ID, interrupted, publication, settings.Debounce); err != nil {
				s.logf("finish auto-post for job %d: %v (running jobs are recovered on restart)", job.ID, err)
				return
			}
		}
		if parent.Err() == nil {
			wakeAfterExit = true
		}
	}()
}

func hasAnyUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

func writeUsageReportAtomic(dir string, rep review.UsageReport) error {
	out, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp, err := os.CreateTemp(dir, "usage-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, "usage.json")); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// mergePriorUsageFile carries forward token usage recorded in a previous
// attempt's log directory before UpdateJob overwrites job.LogDir on retry.
// If writing into nextDir fails, it best-effort persists the combined total
// back into priorDir so the current attempt's tokens are still retained while
// job.LogDir remains pointed at priorDir.

func mergePriorUsageFile(priorDir, nextDir string, fallbackCurrent llm.Usage) error {
	priorData, err := os.ReadFile(filepath.Join(priorDir, "usage.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var prior review.UsageReport
	if err := json.Unmarshal(priorData, &prior); err != nil {
		return err
	}
	if !hasAnyUsage(prior.Total) {
		return nil
	}
	var current review.UsageReport
	nextPath := filepath.Join(nextDir, "usage.json")
	if nextData, err := os.ReadFile(nextPath); err == nil {
		if uerr := json.Unmarshal(nextData, &current); uerr != nil {
			current = review.UsageReport{Total: fallbackCurrent}
		}
	} else {
		current = review.UsageReport{Total: fallbackCurrent}
	}
	current.Total.Add(prior.Total)
	current.CacheHitRate = current.Total.CacheHitRate()
	current.ReasoningTokens = current.Total.Reasoning
	current.ReasoningShare = current.Total.ReasoningShare()
	if err := writeUsageReportAtomic(nextDir, current); err != nil {
		_ = writeUsageReportAtomic(priorDir, current)
		return err
	}
	return nil
}

func readJobUsageOutcome(logDir string) (store.JobUsage, bool) {
	if logDir == "" {
		return store.JobUsage{}, false
	}
	data, err := os.ReadFile(filepath.Join(logDir, "usage.json"))
	if err != nil {
		return store.JobUsage{}, false
	}
	var rep review.UsageReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return store.JobUsage{}, false
	}
	return store.JobUsage{
		UncachedInput: rep.Total.UncachedInput,
		CacheRead:     rep.Total.CacheRead,
		CacheWrite:    rep.Total.CacheWrite,
		Output:        rep.Total.Output,
		Reasoning:     rep.Total.Reasoning,
	}, true
}
