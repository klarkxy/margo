package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/state/legacy"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

var ErrAlreadyRunning = errors.New("margo serve is already running")

func Run(ctx context.Context, logw io.Writer) error {
	return RunReplacing(ctx, logw, "")
}

// RunReplacing starts the actual serving process. A nonempty predecessor
// selects the exact service instance that agreed to hand over its journal.
func RunReplacing(ctx context.Context, logw io.Writer, predecessor string) error {
	scheduler := gh.NewReadScheduler()
	defer scheduler.Close()
	stop := context.AfterFunc(ctx, scheduler.Close)
	defer stop()
	return runService(ctx, logw, predecessor, func(ctx context.Context, user string) (*gh.Client, error) {
		client, err := gh.NewClientFor(ctx, user)
		if client != nil {
			client.Scheduler = scheduler
		}
		return client, err
	}, nil)
}

func run(ctx context.Context, logw io.Writer, newGitHub func(context.Context, string) (*gh.Client, error), executor engine.Executor) error {
	return runService(ctx, logw, "", newGitHub, executor)
}

func runService(ctx context.Context, logw io.Writer, predecessor string, newGitHub func(context.Context, string) (*gh.Client, error), executor engine.Executor) error {
	stateDir, err := store.StateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	lock, err := claimService(ctx, stateDir, predecessor, newGitHub)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	logw, closeLog := openServeLog(logw, serveLogPath(stateDir), maxServeLogBytes)
	defer closeLog()
	cfg, startupRevision := lock.config, lock.revision
	startupLogin, github := lock.login, lock.github
	if predecessor == "" {
		github, err = newGitHub(ctx, cfg.GitHub.User)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(logw, "warning: GitHub credentials unavailable at startup (%v); sign in from Margo or configure gh\n", err)
		github = nil
	} else if predecessor == "" && strings.TrimSpace(cfg.GitHub.User) != "" {
		login, err := github.VerifyIdentity(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(logw, "warning: GitHub identity verification failed at startup (%v); GitHub operations paused until resolved\n", err)
			github = nil
		} else {
			startupLogin = login
			fmt.Fprintf(logw, "GitHub identity: %s\n", login)
			logWatchIdentity(logw, cfg, login)
		}
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(logw, time.Now().Format("2006-01-02 15:04:05")+" "+format+"\n", args...)
	}
	if err := migrateLegacy(ctx, stateDir, logf); err != nil {
		return err
	}
	st, err := state.Open(stateDir)
	if err != nil {
		return err
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		return err
	}
	gitx.SetGitHubUser(cfg.GitHub.User)
	var ghStateMu sync.RWMutex
	currentGitHub := github
	activeGitHubCfg := cfg.GitHub
	getGitHub := func() *gh.Client {
		ghStateMu.RLock()
		defer ghStateMu.RUnlock()
		return currentGitHub
	}
	getActiveGitHubCfg := func() store.GitHubConfig {
		ghStateMu.RLock()
		defer ghStateMu.RUnlock()
		return activeGitHubCfg
	}
	loadRuntimeConfig, configFile, loadForPost, loadForAutoPost := configLoadersWithGitHub(cfg, startupRevision, logw, getActiveGitHubCfg)
	openReposByOwner := func() (map[string][]string, error) {
		grouped := map[string][]string{}
		for _, key := range book.Keys() {
			if book.Request(key) != nil || book.HasOpenDraft(key) {
				name := key.FullName()
				if !slices.Contains(grouped[key.Owner], name) {
					grouped[key.Owner] = append(grouped[key.Owner], name)
				}
			}
		}
		return grouped, nil
	}
	// Give the production watcher enough round budget for serialized multi-repo
	// discovery and PR listing while concurrent reviews share the GitHub read queue.
	w := watch.New(watch.Options{
		GitHub:       github,
		Owners:       st,
		Pulls:        watch.NewMemoryPullsCache(),
		RoundBudget:  3 * time.Minute,
		ProbeReserve: 20 * time.Second,
		Logf:         logf,
		OpenRepos:    openReposByOwner,
	})
	pool := review.NewWorkerPool(store.EffectiveWorkerConcurrency(cfg))
	live := review.NewLiveTracker()
	var eng *engine.Engine
	sampler := perf.NewSampler(5*time.Second, 720, func() (workers, limit, running int) {
		if eng == nil {
			return 0, 0, 0
		}
		return pool.InUse(), pool.Limit(), eng.Snapshot().Running
	})
	if executor == nil {
		executor = &engine.RunnerExecutor{GitHub: github, GitHubFunc: getGitHub, NewGitHub: newGitHub, Book: book, Pool: pool, Live: live, Sampler: sampler, Logf: logf, CanWriteReview: w.CanWriteReview}
	}
	lastPriority := ""
	eng, err = engine.New(engine.Options{
		Store:    st,
		Book:     book,
		Watcher:  w,
		Executor: executor,
		Publisher: &engine.RunnerPublisher{
			GitHub: github, GitHubFunc: getGitHub, NewGitHub: newGitHub, Book: book, LoadForPost: loadForPost, LoadForAutoPost: loadForAutoPost,
			CanWriteReview: w.CanWriteReview, WriteReviewAvailable: w.WriteReviewAvailable, Logf: logf,
		},
		LoadConfig:   loadRuntimeConfig,
		LoadActive:   configFile.LoadActive,
		Pool:         pool,
		Logf:         logf,
		InitialLogin: startupLogin,
		OnPriority: func(cfg store.Config) {
			priority := cfg.ProcessPriority
			if priority == "" {
				priority = "low"
			}
			if priority == lastPriority {
				return
			}
			if err := proc.SetLowPriority(priority == "low"); err != nil {
				logf("set process priority %s: %v", priority, err)
			}
			lastPriority = priority
			sampler.SetPriority(priority)
		},
	})
	if err != nil {
		return err
	}
	handler := api.NewServer(api.Backend{
		BeginHandoff: func(ctx context.Context, req api.HandoffRequest) error {
			// Called under the local API's exclusive mutation lock.
			expected := req.Revision
			onDisk, revision, active, err := configFile.LoadSnapshot()
			if err != nil {
				return err
			}
			if expected == "" || revision != expected || active != expected ||
				!strings.EqualFold(onDisk.GitHub.User, getActiveGitHubCfg().User) {
				return errors.New("configuration changed during restart; check the active account and retry")
			}
			activeViewer, err := handoffIdentity(ctx, getGitHub(), eng.Snapshot().Me)
			if err != nil {
				return err
			}
			if activeViewer.ID != req.Identity.ID || !strings.EqualFold(activeViewer.Login, req.Identity.Login) {
				return errors.New("replacement GitHub account differs from the running service")
			}
			return eng.BeginHandoffIf(ctx, func() error { return acceptHandoff(stateDir, req.Offer) })
		},
		Engine: eng, Watcher: w, GitHub: github, NewGitHub: newGitHub,
		OnGitHubChanged: func(_ context.Context, client *gh.Client, ghCfg store.GitHubConfig) {
			ghStateMu.Lock()
			if currentGitHub != nil && currentGitHub != client {
				currentGitHub.RetireReads()
			}
			currentGitHub = client
			activeGitHubCfg = ghCfg
			ghStateMu.Unlock()
			gitx.SetGitHubUser(ghCfg.User)
			w.SetGitHub(client)
		},
		Config: loadRuntimeConfig, ConfigFile: configFile, Sampler: sampler, Pool: pool, Live: live, StateDir: stateDir,
	})
	addr, stopServer, err := api.Listen(ctx, handler, "")
	if err != nil {
		return err
	}
	defer stopServer()
	samplerCtx, cancelSampler := context.WithCancel(ctx)
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		sampler.Run(samplerCtx)
	}()
	defer func() {
		cancelSampler()
		samplerWG.Wait()
	}()
	fmt.Fprintf(logw, "Margo service listening on %s\n", addr)
	return eng.Run(ctx)
}

// An empty legacy watch selector is normal after migration to routes.
// A named GitHub account can also be the author's own account.
func logWatchIdentity(w io.Writer, cfg store.Config, login string) {
	if cfg.Watch.Who == "" && cfg.Watch.Authors == nil {
		return
	}
	rule, ok := store.LegacyWatchRule(cfg.Watch.Who, cfg.Watch.Authors)
	if ok && len(rule.Who) == 1 && rule.Who[0] == store.RouteWhoMe {
		fmt.Fprintf(w, "Legacy watch rule matches pull requests authored by %q.\n", login)
	}
}

var v2StateEntries = []string{
	"format.json",
	"prs",
	"attempts",
	"settings.json",
	"watch-cache.json",
	"legacy-import.json",
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func migrateLegacy(ctx context.Context, stateDir string, logf func(format string, args ...any)) error {
	marker := filepath.Join(stateDir, "import-in-progress")
	dbPath := filepath.Join(stateDir, "margo.db")
	markerExists, err := pathExists(marker)
	if err != nil {
		return fmt.Errorf("stat import marker: %w", err)
	}
	dbExists, err := pathExists(dbPath)
	if err != nil {
		return fmt.Errorf("stat legacy database: %w", err)
	}
	formatExists, err := pathExists(filepath.Join(stateDir, "format.json"))
	if err != nil {
		return fmt.Errorf("stat format.json: %w", err)
	}

	if markerExists {
		if dbExists {
			for _, victim := range v2StateEntries {
				if err := os.RemoveAll(filepath.Join(stateDir, victim)); err != nil {
					return fmt.Errorf("clear partial import %s: %w", victim, err)
				}
			}
			return importLegacy(ctx, stateDir, dbPath, marker, logf)
		}
		for _, suffix := range []string{"wal", "shm"} {
			leftover := dbPath + "-" + suffix
			exists, err := pathExists(leftover)
			if err != nil {
				return fmt.Errorf("stat orphaned legacy %s: %w", suffix, err)
			}
			if exists {
				orphan, err := uniqueOrphanPath(dbPath, suffix, time.Now())
				if err != nil {
					return fmt.Errorf("choose orphan path for legacy %s: %w", suffix, err)
				}
				if err := state.RenameFile(leftover, orphan); err != nil {
					return fmt.Errorf("rename orphaned legacy %s: %w", suffix, err)
				}
				logf("renamed orphaned legacy database %s to %s", leftover, filepath.Base(orphan))
			}
		}
		return os.Remove(marker)
	}
	if formatExists && dbExists {
		logf("legacy margo.db ignored; state already migrated")
		return nil
	}
	if !formatExists && dbExists {
		for _, name := range v2StateEntries {
			exists, err := pathExists(filepath.Join(stateDir, name))
			if err != nil {
				return fmt.Errorf("stat %s: %w", name, err)
			}
			if exists {
				return fmt.Errorf("%w: %s exists alongside legacy margo.db without format.json", state.ErrUnknownLayout, filepath.Join(stateDir, name))
			}
		}
		return importLegacy(ctx, stateDir, dbPath, marker, logf)
	}
	return nil
}

func importLegacy(ctx context.Context, stateDir, dbPath, marker string, logf func(format string, args ...any)) error {
	if err := writeFileSync(marker, []byte("importing\n")); err != nil {
		return fmt.Errorf("write import marker: %w", err)
	}
	st, err := state.Open(stateDir)
	if err != nil {
		return err
	}
	now := time.Now()
	report, err := legacy.Import(ctx, dbPath, st, now)
	if err != nil {
		return fmt.Errorf("import legacy state: %w", err)
	}
	drafts, findings, attempts := 0, 0, 0
	for _, n := range report.DraftsImported {
		drafts += n
	}
	for _, n := range report.FindingsImported {
		findings += n
	}
	for _, n := range report.AttemptsByOutcome {
		attempts += n
	}
	logf("imported legacy state: %d PR docs, %d drafts, %d findings, %d attempts", report.PRDocsWritten, drafts, findings, attempts)
	suffix, err := chooseMigratedSuffix(stateDir, now)
	if err != nil {
		return fmt.Errorf("choose migrated database name: %w", err)
	}
	for _, pair := range [][2]string{
		{"margo.db", "margo.db.migrated" + suffix},
		{"margo.db-wal", "margo.db.migrated" + suffix + "-wal"},
		{"margo.db-shm", "margo.db.migrated" + suffix + "-shm"},
	} {
		from := filepath.Join(stateDir, pair[0])
		exists, err := pathExists(from)
		if err != nil {
			return fmt.Errorf("stat %s: %w", pair[0], err)
		}
		if !exists {
			continue
		}
		if err := state.RenameFile(from, filepath.Join(stateDir, pair[1])); err != nil {
			return fmt.Errorf("rename %s: %w", pair[0], err)
		}
	}
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("remove import marker: %w", err)
	}
	return nil
}

func migratedTargetsFree(stateDir, suffix string) (bool, error) {
	for _, name := range []string{
		"margo.db.migrated" + suffix,
		"margo.db.migrated" + suffix + "-wal",
		"margo.db.migrated" + suffix + "-shm",
	} {
		exists, err := pathExists(filepath.Join(stateDir, name))
		if err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	return true, nil
}

func chooseMigratedSuffix(stateDir string, now time.Time) (string, error) {
	free, err := migratedTargetsFree(stateDir, "")
	if err != nil {
		return "", err
	}
	if free {
		return "", nil
	}
	base := fmt.Sprintf("-%d", now.Unix())
	free, err = migratedTargetsFree(stateDir, base)
	if err != nil {
		return "", err
	}
	if free {
		return base, nil
	}
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		free, err := migratedTargetsFree(stateDir, candidate)
		if err != nil {
			return "", err
		}
		if free {
			return candidate, nil
		}
	}
}

func uniqueOrphanPath(dbPath, suffix string, now time.Time) (string, error) {
	base := fmt.Sprintf("%s.migrated-orphan-%d-%s", dbPath, now.Unix(), suffix)
	exists, err := pathExists(base)
	if err != nil {
		return "", err
	}
	if !exists {
		return base, nil
	}
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s.migrated-orphan-%d-%d-%s", dbPath, now.Unix(), n, suffix)
		exists, err := pathExists(candidate)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
}

func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func configLoaders(startup store.Config, startupRevision string, logw io.Writer) (func() (store.Config, error), *api.ConfigFile, func() (store.Config, error)) {
	runtime, file, strict, _ := configLoadersWithGitHub(startup, startupRevision, logw, func() store.GitHubConfig { return startup.GitHub })
	return runtime, file, strict
}

func configLoadersWithGitHub(startup store.Config, startupRevision string, logw io.Writer, activeGitHub func() store.GitHubConfig) (func() (store.Config, error), *api.ConfigFile, func() (store.Config, error), func() (store.Config, string, error)) {
	var mu sync.Mutex
	lastGood := startup
	lastGoodRevision := startupRevision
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
		if err == nil && hadConfigFile {
			if checkErr := store.ValidateModelTransition(lastGood, cfg); checkErr != nil {
				return lastGood, revision, checkErr
			}
		}
		if err == nil {
			lastGood = cfg
			lastGoodRevision = revision
			hadConfigFile = revision != store.MissingConfigRevision
			lastError = ""
		}
		return cfg, revision, err
	}
	load := func(strict bool) (store.Config, string, error) {
		mu.Lock()
		defer mu.Unlock()
		_, _, err := read()
		if err != nil {
			if strict {
				return store.Config{}, "", err
			}
			if err.Error() != lastError {
				fmt.Fprintf(logw, "reload config.json failed; using last valid configuration: %v\n", err)
				lastError = err.Error()
			}
		}
		cfg := lastGood
		if activeGitHub != nil {
			cfg.GitHub = activeGitHub()
		} else {
			cfg.GitHub = startup.GitHub
		}
		return cfg, lastGoodRevision, nil
	}
	snapshot := func() (store.Config, string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		cfg, revision, err := read()
		if revision == store.MissingConfigRevision {
			err = nil
		}
		return cfg, revision, lastGoodRevision, err
	}
	save := func(cfg store.Config, revision string, remove func(string) error) (string, *store.ProviderKeyCleanup, error) {
		mu.Lock()
		defer mu.Unlock()
		if hadConfigFile {
			if err := store.ValidateModelTransition(lastGood, cfg); err != nil {
				return "", nil, err
			}
		}
		next, pending, err := store.SaveConfigWithProviderCleanup(cfg, revision, remove)
		if err == nil {
			lastGood = cfg
			lastGoodRevision = next
			hadConfigFile = true
		}
		return next, pending, err
	}
	file := &api.ConfigFile{
		LoadActive:   func() (store.Config, string, error) { return load(false) },
		LoadSnapshot: snapshot,
		Load: func() (store.Config, string, error) {
			cfg, rev, _, err := snapshot()
			return cfg, rev, err
		},
		SaveWithProviderCleanup: save,
		Save: func(cfg store.Config, revision string) (string, error) {
			next, _, err := save(cfg, revision, nil)
			return next, err
		},
		Raw: func() ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			return store.ReadConfigFile()
		},
	}
	loader := func(strict bool) func() (store.Config, error) {
		return func() (store.Config, error) { cfg, _, err := load(strict); return cfg, err }
	}
	loadForAutoPost := func() (store.Config, string, error) {
		mu.Lock()
		defer mu.Unlock()
		_, _, err := read()
		if err != nil {
			return store.Config{}, "", err
		}
		cfg := lastGood
		diskUser := cfg.GitHub.User
		if activeGitHub != nil {
			cfg.GitHub = activeGitHub()
		} else {
			cfg.GitHub = startup.GitHub
		}
		return cfg, diskUser, nil
	}
	return loader(false), file, loader(true), loadForAutoPost
}
