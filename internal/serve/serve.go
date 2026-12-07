package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/service"
	"github.com/klarkxy/margo/internal/store"
)

var ErrAlreadyRunning = errors.New("margo serve is already running")

func Run(ctx context.Context, logw io.Writer) error {
	return run(ctx, logw, gh.NewClientFor, nil, 0)
}

func run(ctx context.Context, logw io.Writer, newGitHub func(context.Context, string) (*gh.Client, error), review service.ReviewFunc, workerTick time.Duration) error {
	state, err := store.StateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(state, "serve.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return ErrAlreadyRunning
	}
	defer lock.Unlock()
	cfg, startupRevision, err := store.LoadConfigRevision()
	if err != nil {
		return fmt.Errorf("load startup config: %w", err)
	}
	github, err := newGitHub(ctx, cfg.GitHub.User)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.GitHub.User) != "" {
		login, err := github.VerifyIdentity(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(logw, "GitHub identity: %s\n", login)
		if cfg.Watch.Who == "" || cfg.Watch.Who == "mine" {
			fmt.Fprintf(logw, "warning: github.user is %q, so watch.who=mine compares PR authors against the bot account and matches nothing; set watch.who to \"all\" or \"requested\" in config.json\n", cfg.GitHub.User)
		}
	}
	db, err := store.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	gitx.SetGitHubUser(cfg.GitHub.User)
	loadRuntimeConfig, configFile, loadForPost := configLoaders(cfg, startupRevision, logw)
	var svc *service.Service
	sampler := perf.NewSampler(5*time.Second, 720, func() (workers, limit, running int) {
		if svc == nil {
			return 0, 0, 0
		}
		pool := svc.Pool()
		return pool.InUse(), pool.Limit(), svc.RunningCount()
	})
	svc = service.New(service.Options{DB: db, GitHub: github, LoadConfig: loadRuntimeConfig, LoadForPost: loadForPost, Review: review, WorkerTick: workerTick, Sampler: sampler, Logf: func(format string, args ...any) {
		fmt.Fprintf(logw, time.Now().Format("2006-01-02 15:04:05")+" "+format+"\n", args...)
	}})
	go sampler.Run(ctx)
	handler := api.NewServer(db, github, loadRuntimeConfig, configFile)
	handler.SetSampler(sampler)
	handler.SetWake(svc.Wake)
	handler.SetHealth(func() api.DaemonHealth { return daemonHealth(svc.Health()) })
	handler.SetRepoAccess(svc.RepoAccess, svc.CanWriteReview)
	handler.SetWatchedRepos(svc.WatchedRepoNames)
	addr, stopServer, err := api.Listen(ctx, handler, "")
	if err != nil {
		return err
	}
	defer stopServer()
	fmt.Fprintf(logw, "Margo service listening on %s\n", addr)
	return svc.Run(ctx)
}

func daemonHealth(snapshot service.Health) api.DaemonHealth {
	health := api.DaemonHealth{
		Readiness:            string(snapshot.Readiness),
		LastSuccessfulPollAt: snapshot.LastSuccessfulPollAt,
	}
	if summary := snapshot.PollSummary; summary != nil {
		health.PollSummary = &api.PollSummary{
			FailureKind:      summary.FailureKind,
			FailedOwners:     summary.FailedOwners,
			FailedRepos:      summary.FailedRepos,
			SkippedRepos:     summary.SkippedRepos,
			RateLimited:      summary.RateLimited,
			RateLimitResetAt: summary.RateLimitResetAt,
		}
	}
	return health
}

func configLoaders(startup store.Config, startupRevision string, logw io.Writer) (func() (store.Config, error), *api.ConfigFile, func() (store.Config, error)) {
	var mu sync.Mutex
	lastGood := startup
	hadConfigFile := startupRevision != store.MissingConfigRevision
	lastError := ""
	read := func() (store.Config, string, error) {
		loadFile := store.LoadConfigRevision
		if hadConfigFile {
			loadFile = func() (store.Config, string, error) {
				return store.LoadConfigRevisionWithFallback(lastGood)
			}
		}
		cfg, revision, err := loadFile()
		if err == nil && revision == store.MissingConfigRevision && hadConfigFile {
			return lastGood, revision, errors.New("config.json is missing")
		}
		if err == nil {
			lastGood = cfg
			hadConfigFile = revision != store.MissingConfigRevision
			lastError = ""
		}
		return cfg, revision, err
	}
	load := func(strict bool) (store.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		_, _, err := read()
		if err != nil {
			if strict {
				return store.Config{}, err
			}
			if err.Error() != lastError {
				fmt.Fprintf(logw, "reload config.json failed; using last valid configuration: %v\n", err)
				lastError = err.Error()
			}
		}
		cfg := lastGood
		cfg.GitHub = startup.GitHub
		return cfg, nil
	}
	file := &api.ConfigFile{
		Load: func() (store.Config, string, error) {
			mu.Lock()
			defer mu.Unlock()
			cfg, revision, err := read()
			if revision == store.MissingConfigRevision {
				err = nil
			}
			return cfg, revision, err
		},
		Save: func(cfg store.Config, revision string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			next, err := store.SaveConfigAtRevision(cfg, revision)
			if err == nil {
				lastGood = cfg
				hadConfigFile = true
			}
			return next, err
		},
	}
	return func() (store.Config, error) { return load(false) }, file, func() (store.Config, error) { return load(true) }
}
