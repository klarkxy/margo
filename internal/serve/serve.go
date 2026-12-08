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
	return run(ctx, logw, gh.NewClientFor, nil)
}

func run(ctx context.Context, logw io.Writer, newGitHub func(context.Context, string) (*gh.Client, error), executor engine.Executor) error {
	stateDir, err := store.StateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(stateDir, "serve.lock"))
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
	loadRuntimeConfig, configFile, loadForPost := configLoaders(cfg, startupRevision, logw)
	w := watch.New(watch.Options{GitHub: github, Owners: st, Pulls: watch.NewMemoryPullsCache(), Logf: logf})
	pool := review.NewWorkerPool(2)
	var eng *engine.Engine
	sampler := perf.NewSampler(5*time.Second, 720, func() (workers, limit, running int) {
		if eng == nil {
			return 0, 0, 0
		}
		return pool.InUse(), pool.Limit(), eng.Snapshot().Running
	})
	if executor == nil {
		executor = &engine.RunnerExecutor{GitHub: github, Book: book, Pool: pool, Sampler: sampler, Logf: logf, CanWriteReview: w.CanWriteReview}
	}
	lastPriority := ""
	eng, err = engine.New(engine.Options{
		Store:    st,
		Book:     book,
		Watcher:  w,
		Executor: executor,
		Publisher: &engine.RunnerPublisher{
			GitHub: github, Book: book, LoadForPost: loadForPost,
			CanWriteReview: w.CanWriteReview, WriteReviewAvailable: w.WriteReviewAvailable, Logf: logf,
		},
		LoadConfig: loadRuntimeConfig,
		Pool:       pool,
		Logf:       logf,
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
	go sampler.Run(ctx)
	handler := api.NewServer(api.Backend{
		Engine: eng, Watcher: w, GitHub: github,
		Config: loadRuntimeConfig, ConfigFile: configFile, Sampler: sampler,
	})
	addr, stopServer, err := api.Listen(ctx, handler, "")
	if err != nil {
		return err
	}
	defer stopServer()
	fmt.Fprintf(logw, "Margo service listening on %s\n", addr)
	return eng.Run(ctx)
}

// migrateLegacy performs the first-start import of the legacy SQLite state
// into the v2 file layout. The marker file import-in-progress makes crash
// recovery possible: a leftover marker means a previous import was
// interrupted and is redone from scratch.
func migrateLegacy(ctx context.Context, stateDir string, logf func(format string, args ...any)) error {
	marker := filepath.Join(stateDir, "import-in-progress")
	dbPath := filepath.Join(stateDir, "margo.db")
	_, markerErr := os.Stat(marker)
	markerExists := markerErr == nil
	_, dbErr := os.Stat(dbPath)
	dbExists := dbErr == nil
	_, formatErr := os.Stat(filepath.Join(stateDir, "format.json"))
	formatExists := formatErr == nil

	if markerExists {
		if dbExists {
			for _, victim := range []string{"format.json", "prs", "attempts", "settings.json", "watch-cache.json", "legacy-import.json"} {
				if err := os.RemoveAll(filepath.Join(stateDir, victim)); err != nil {
					return fmt.Errorf("clear partial import %s: %w", victim, err)
				}
			}
			return importLegacy(ctx, stateDir, dbPath, marker, logf)
		}
		for _, suffix := range []string{"wal", "shm"} {
			leftover := dbPath + "-" + suffix
			if _, err := os.Stat(leftover); err == nil {
				orphan := fmt.Sprintf("%s.migrated-orphan-%d-%s", dbPath, time.Now().Unix(), suffix)
				if err := os.Rename(leftover, orphan); err != nil {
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
	report, err := legacy.Import(ctx, dbPath, st, time.Now())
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
	logf("imported legacy state: %d PR docs, %d drafts, %d findings, %d attempts", report.Rows["pulls"], drafts, findings, attempts)
	suffix := ""
	if _, err := os.Stat(dbPath + ".migrated"); err == nil {
		suffix = fmt.Sprintf("-%d", time.Now().Unix())
	}
	for _, pair := range [][2]string{
		{"margo.db", "margo.db.migrated" + suffix},
		{"margo.db-wal", "margo.db.migrated" + suffix + "-wal"},
		{"margo.db-shm", "margo.db.migrated" + suffix + "-shm"},
	} {
		from := filepath.Join(stateDir, pair[0])
		if _, err := os.Stat(from); err != nil {
			continue
		}
		if err := os.Rename(from, filepath.Join(stateDir, pair[1])); err != nil {
			return fmt.Errorf("rename %s: %w", pair[0], err)
		}
	}
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("remove import marker: %w", err)
	}
	return nil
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
