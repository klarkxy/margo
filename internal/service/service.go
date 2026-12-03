package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type ReviewFunc func(ctx context.Context, d runner.Deps, req runner.PRRequest) (runner.PRResult, error)

type Options struct {
	DB         *store.DB
	GitHub     *gh.Client
	LoadConfig func() (store.Config, error)
	Review     ReviewFunc
	Now        func() time.Time
	Logf       func(format string, args ...any)
	WorkerTick time.Duration
}

type Service struct {
	db         *store.DB
	github     *gh.Client
	loadConfig func() (store.Config, error)
	review     ReviewFunc
	now        func() time.Time
	logf       func(format string, args ...any)
	workerTick time.Duration

	mu       sync.Mutex
	running  map[int64]context.CancelFunc
	user     string
	repoErr  map[string]string
	lastPoll time.Time
	polling  bool
	wg       sync.WaitGroup
}

func New(opts Options) *Service {
	if opts.LoadConfig == nil {
		opts.LoadConfig = store.LoadConfig
	}
	if opts.Review == nil {
		opts.Review = runner.ReviewPR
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
	return &Service{db: opts.DB, github: opts.GitHub, loadConfig: opts.LoadConfig, review: opts.Review, now: opts.Now, logf: opts.Logf, workerTick: opts.WorkerTick, running: map[int64]context.CancelFunc{}, repoErr: map[string]string{}}
}

func (s *Service) settings() (store.Config, store.WatchSettings, error) {
	cfg, err := s.loadConfig()
	if err != nil {
		return cfg, store.WatchSettings{}, err
	}
	settings, err := store.ResolveWatch(cfg)
	return cfg, settings, err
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

// Tick performs one scheduling pass and starts a poll when interval has elapsed.
func (s *Service) Tick(ctx context.Context) {
	interval := 2 * time.Minute
	if _, settings, err := s.settings(); err != nil {
		s.logOnce("settings", err)
	} else {
		interval = settings.Interval
	}
	if s.pollDue(interval) && s.beginPoll() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.endPoll()
			if err := s.PollOnce(ctx); err != nil {
				s.logOnce("poll", err)
			}
		}()
	}
	if err := s.WorkOnce(ctx); err != nil {
		s.logOnce("worker", err)
	}
}

func (s *Service) Run(ctx context.Context) error {
	if err := s.db.RecoverRunningServiceJobs(); err != nil {
		s.logf("recover running jobs: %v", err)
	}
	if cfg, settings, err := s.settings(); err != nil {
		s.logOnce("settings", err)
	} else {
		s.cleanupLogs(settings.KeepDays)
		for _, repo := range cfg.Repos {
			if repo.Path != "" {
				source.PruneWorktrees(ctx, repo.Path)
			}
		}
	}
	s.Tick(ctx)
	ticker := time.NewTicker(s.workerTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return nil
		case <-ticker.C:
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
	message := err.Error()
	s.mu.Lock()
	changed := s.repoErr[repo] != message
	if changed {
		s.repoErr[repo] = message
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

func (s *Service) pollRepo(ctx context.Context, cfg store.Config, settings store.WatchSettings, repoCfg store.RepoConfig, me string) error {
	owner, repoName, ok := splitRepo(repoCfg.Name)
	if !ok {
		return fmt.Errorf("invalid repo name %q", repoCfg.Name)
	}
	repo := strings.ToLower(repoCfg.Name)
	cache := gh.PullsCache{}
	if cacheText, err := s.db.GetPullsCache(repo); err == nil && cacheText != "" {
		_ = json.Unmarshal([]byte(cacheText), &cache)
	}
	pulls, updatedCache, err := s.github.ListOpenPulls(ctx, owner, repoName, cache)
	if err != nil {
		return err
	}
	if data, err := json.Marshal(updatedCache); err == nil {
		_ = s.db.SavePullsCache(repo, string(data))
	}
	now := s.now()
	seen := map[int]bool{}
	for _, ghPull := range pulls {
		seen[ghPull.Number] = true
		stored, getErr := s.db.GetPull(repo, ghPull.Number)
		exists := getErr == nil
		headSeen := now
		headChanged := true
		if exists && strings.EqualFold(stored.HeadSHA, ghPull.HeadSHA) {
			headChanged = false
			if stored.HeadSeenAt != nil {
				headSeen = *stored.HeadSeenAt
			}
		}
		if exists && headChanged {
			_ = s.db.UpdateQueuedHead(repo, ghPull.Number, ghPull.HeadSHA)
			_ = s.db.SetQueuedNotBefore(repo, ghPull.Number, now.Add(settings.Debounce))
			_ = s.db.RequestCancel(repo, ghPull.Number, store.CancelRestart)
			for _, job := range s.db.ErrorJobs(repo, ghPull.Number) {
				_ = s.db.DiscardJob(job.ID)
			}
		}
		tracked := matchWho(settings.Who, me, ghPull) || (exists && stored.Tracked)
		eligible := tracked && !ghPull.Draft && authorAllowed(settings.Authors, ghPull.AuthorAssociation)
		updatedAt := ghPull.UpdatedAt
		pull := store.Pull{Repo: repo, Number: ghPull.Number, Title: ghPull.Title, Author: ghPull.Author, AuthorAssociation: ghPull.AuthorAssociation, HTMLURL: ghPull.HTMLURL, HeadSHA: ghPull.HeadSHA, HeadSeenAt: &headSeen, Draft: ghPull.Draft, Tracked: tracked, Eligible: eligible, State: "open", UpdatedAt: &updatedAt}
		if err := s.db.UpsertPull(pull); err != nil {
			return err
		}
		if eligible && now.Sub(headSeen) >= settings.Debounce && !s.db.HasDraftForHead(owner, repoName, ghPull.Number, ghPull.HeadSHA) && !s.db.HeadHandled(repo, ghPull.Number, ghPull.HeadSHA) {
			_, _ = s.db.EnqueueJob(store.JobKindWatch, repo, ghPull.Number, ghPull.HeadSHA, "")
		}
	}
	for _, stored := range s.db.OpenPulls(repo) {
		if stored.State != "open" || seen[stored.Number] {
			continue
		}
		if err := s.db.RequestCancel(repo, stored.Number, store.CancelStop); err != nil {
			s.logRepoError(repo, err)
			continue
		}
		if err := s.db.CancelQueuedJobs(repo, stored.Number); err != nil {
			s.logRepoError(repo, err)
			continue
		}
		if err := s.db.DiscardErrorJobs(repo, stored.Number); err != nil {
			s.logRepoError(repo, err)
			continue
		}
		if err := s.db.MarkPRDraftsStale(owner, repoName, stored.Number); err != nil {
			s.logRepoError(repo, err)
			continue
		}
		stored.State = "closed"
		_ = s.db.UpsertPull(stored)
		if repoCfg.Path != "" {
			if cmd, err := gitx.Command(ctx, repoCfg.Path, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", stored.Number)); err == nil {
				_ = cmd.Run()
			}
		}
	}
	return nil
}

func (s *Service) PollOnce(ctx context.Context) error {
	cfg, settings, err := s.settings()
	if err != nil {
		return err
	}
	if s.db.Paused() {
		return nil
	}
	me, err := s.currentUser(ctx)
	if err != nil {
		return err
	}
	for _, repoCfg := range cfg.Repos {
		if !repoCfg.Watch || repoCfg.Name == "" {
			continue
		}
		if remaining, reset, ok := s.github.RateLimit(); ok && remaining < 10 && reset.After(s.now()) {
			break
		}
		if err := s.pollRepo(ctx, cfg, settings, repoCfg, me); err != nil {
			s.logRepoError(repoCfg.Name, err)
		}
	}
	return nil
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

func (s *Service) cleanupLogs(keepDays int) {
	cache, err := store.CacheDir()
	if err != nil || keepDays <= 0 {
		return
	}
	cutoff := s.now().Add(-time.Duration(keepDays) * 24 * time.Hour)
	entries, err := os.ReadDir(filepath.Join(cache, "logs"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(cache, "logs", entry.Name()))
		}
	}
}

func (s *Service) runningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

func (s *Service) cancelRequestedJobs() {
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
	for _, job := range jobs {
		if s.db.CancelRequested(job.id) != 0 {
			job.cancel()
		}
	}
}

func (s *Service) WorkOnce(ctx context.Context) error {
	cfg, settings, err := s.settings()
	if err != nil {
		return err
	}
	now := s.now()
	_ = s.db.ExpireDirectJobs(now.Add(-2 * time.Minute))
	s.cancelRequestedJobs()
	for s.runningCount() < settings.MaxJobs {
		allowWatch := s.db.CountWatchStartedSince(now.Add(-time.Hour)) < settings.PerHour && s.db.CountWatchStartedSince(now.Add(-24*time.Hour)) < settings.PerDay
		job, ok, err := s.db.ClaimNextJob(now, allowWatch)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		s.startJob(ctx, cfg, settings, job)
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

func (s *Service) startJob(parent context.Context, cfg store.Config, settings store.WatchSettings, job store.Job) {
	jobCtx, cancel := context.WithTimeout(parent, settings.JobTimeout)
	s.mu.Lock()
	s.running[job.ID] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, job.ID)
			s.mu.Unlock()
			s.cleanupLogs(settings.KeepDays)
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
			Model   string `json:"model"`
			Effort  string `json:"effort"`
			Plan    string `json:"plan"`
			Timeout string `json:"timeout"`
			Full    bool   `json:"full"`
		}{}
		if job.Request != "" {
			_ = json.Unmarshal([]byte(job.Request), &request)
		}
		result, err := s.review(jobCtx, runner.Deps{Config: cfg, DB: s.db, GitHub: s.github, Tracker: jobTracker{db: s.db, job: job.ID}, Stderr: &logLineWriter{logf: s.logf, tag: fmt.Sprintf("job %d", job.ID)}}, runner.PRRequest{Owner: owner, Repo: repoName, Number: job.Number, Model: request.Model, Effort: request.Effort, Plan: request.Plan, Timeout: request.Timeout, Full: request.Full})
		update := store.JobUpdate{}
		if result.Model != "" {
			update.Model = &result.Model
		}
		if result.ModelSource != "" {
			update.ModelSource = &result.ModelSource
		}
		if result.Draft.ID != "" {
			update.DraftID = &result.Draft.ID
		}
		if result.Review.LogDir != "" {
			update.LogDir = &result.Review.LogDir
		}
		_ = s.db.UpdateJob(job.ID, update)
		if err == nil {
			if cfg.Watch.AutoPost && result.Draft.ID != "" {
				postCtx, postCancel := context.WithTimeout(parent, 2*time.Minute)
				_, postErr := runner.Post(postCtx, runner.Deps{Config: cfg, DB: s.db, GitHub: s.github}, result.Draft.ID, nil, func(store.Draft, string) bool { return true })
				postCancel()
				if postErr != nil {
					s.logf("auto-post %s#%d draft %s: %v", job.Repo, job.Number, result.Draft.ID, postErr)
				}
			}
			_ = s.db.FinishJob(job.ID, store.JobStatusDone, "")
			return
		}
		cancelReason := s.db.CancelRequested(job.ID)
		if cancelReason == store.CancelRestart {
			_ = s.db.FinishJob(job.ID, store.JobStatusCanceled, err.Error())
			if job.Kind == store.JobKindQueued {
				_, _ = s.db.EnqueueJob(store.JobKindQueued, job.Repo, job.Number, "", job.Request)
			}
			return
		}
		if cancelReason == store.CancelStop {
			_ = s.db.FinishJob(job.ID, store.JobStatusCanceled, err.Error())
			return
		}
		if errors.Is(err, context.Canceled) && parent.Err() != nil {
			_, _ = s.db.RequeueJob(job.ID, nil, job.Attempts, err.Error())
			return
		}
		if jobCtx.Err() == context.DeadlineExceeded {
			_ = s.db.FinishJob(job.ID, store.JobStatusError, fmt.Sprintf("job timed out after %s", settings.JobTimeout))
			return
		}
		if transient(err) && job.Attempts < 3 {
			notBefore := s.now().Add(backoff(job.Attempts))
			_, _ = s.db.RequeueJob(job.ID, &notBefore, job.Attempts+1, err.Error())
			return
		}
		_ = s.db.FinishJob(job.ID, store.JobStatusError, err.Error())
	}()
}
