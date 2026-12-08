package serve

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/service"
	"github.com/klarkxy/margo/internal/store"
)

func TestDaemonSmoke(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"login":"smoke-bot"}`)
	}))
	t.Cleanup(github.Close)
	newGitHub := func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: github.URL, Token: "fake", HTTP: github.Client()}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	start := func(review service.ReviewFunc) (*api.Client, func()) {
		t.Helper()
		daemonCtx, cancelDaemon := context.WithCancel(context.WithoutCancel(t.Context()))
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			runErr = run(daemonCtx, io.Discard, newGitHub, review, time.Hour)
		}()
		var once sync.Once
		stop := func() {
			once.Do(func() {
				cancelDaemon()
				select {
				case <-done:
					if runErr != nil {
						t.Fatalf("daemon shutdown: %v", runErr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("daemon did not stop after cancellation")
				}
			})
		}
		t.Cleanup(stop)
		for {
			client, err := api.DiscoverContext(ctx)
			if err == nil {
				return client, stop
			}
			if !errors.Is(err, api.ErrNotRunning) {
				t.Fatalf("discover daemon: %v", err)
			}
			select {
			case <-done:
				t.Fatalf("daemon exited before discovery: %v", runErr)
			case <-ctx.Done():
				t.Fatalf("wait for discovery: %v", ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	writeDraft := func(_ context.Context, deps runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		draft := store.Draft{Owner: req.Owner, Repo: req.Repo, Number: req.Number, Title: "Smoke test review"}
		err := deps.Ledger.SaveDraft(&draft)
		return runner.PRResult{Draft: draft}, err
	}
	started := make(chan struct{}, 1)
	client, stop := start(func(ctx context.Context, deps runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		if req.Number == 2 {
			select {
			case started <- struct{}{}:
			case <-ctx.Done():
			}
			<-ctx.Done()
			return runner.PRResult{}, ctx.Err()
		}
		return writeDraft(ctx, deps, req)
	})
	if err := run(ctx, io.Discard, newGitHub, writeDraft, time.Hour); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("run second instance: %v, want %v", err, ErrAlreadyRunning)
	}
	enqueue := func(pr string) int64 {
		t.Helper()
		id, err := client.EnqueueJob(ctx, pr, "", "", "", "", "", false)
		if err != nil {
			t.Fatalf("enqueue %s: %v", pr, err)
		}
		return id
	}
	waitForDraft := func(client *api.Client, id int64, number int) string {
		t.Helper()
		for {
			job, err := client.Job(ctx, id)
			if err != nil {
				t.Fatalf("read job %d: %v", id, err)
			}
			switch job.Status {
			case store.JobStatusDone:
				if job.DraftID == "" {
					t.Fatalf("job %d finished without a draft", id)
				}
				draft, _, err := client.Draft(ctx, job.DraftID)
				if err != nil || draft.ID != job.DraftID || draft.Owner != "o" || draft.Repo != "r" || draft.Number != number || draft.Status != store.DraftOpen {
					t.Fatalf("draft for job %d: %+v, %v", id, draft, err)
				}
				return draft.ID
			case store.JobStatusQueued, store.JobStatusRunning:
			default:
				t.Fatalf("job %d did not complete: %+v", id, job)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("wait for job %d (%s): %v", id, job.Status, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	first := enqueue("o/r#1")
	draftID := waitForDraft(client, first, 1)
	second := enqueue("o/r#2")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("wait for job %d to start: %v", second, ctx.Err())
	}
	stop()
	if _, err := api.DiscoverContext(ctx); !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("discover after shutdown: %v, want %v", err, api.ErrNotRunning)
	}

	restarted, _ := start(writeDraft)
	if got := waitForDraft(restarted, first, 1); got != draftID {
		t.Fatalf("first draft changed after restart: got %q, want %q", got, draftID)
	}
	waitForDraft(restarted, second, 2)
}

func TestRunRejectsUnreadableStartupConfig(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "load startup config:") {
		t.Fatalf("Run returned %v, want a startup config error", err)
	}
}

type startupLog chan struct{}

func (w startupLog) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("Margo service listening on ")) {
		select {
		case w <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestRunPreflightsBeforeUpgradingV4Database(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())

	state := filepath.Join(cache, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, "margo.db")
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}
	raw, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`
		CREATE TABLE schema_version(version INTEGER NOT NULL);
		INSERT INTO schema_version VALUES (4);
		CREATE TABLE drafts(id TEXT PRIMARY KEY, owner TEXT, repo TEXT, number INTEGER, head_sha TEXT,
			status TEXT NOT NULL, posting INTEGER NOT NULL DEFAULT 0, posting_at INTEGER,
			created_at INTEGER NOT NULL, data TEXT NOT NULL, posting_token TEXT);
		CREATE INDEX drafts_owner_repo_number ON drafts(owner, repo, number);
		INSERT INTO drafts(id, owner, repo, number, status, created_at, data)
			VALUES ('old-draft', 'o', 'r', 1, 'open', 1, '{"id":"old-draft","title":"V4 draft"}');
		CREATE TABLE jobs(id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, repo TEXT NOT NULL,
			number INTEGER NOT NULL, head_sha TEXT, status TEXT NOT NULL, stage TEXT,
			attempts INTEGER NOT NULL DEFAULT 0, not_before INTEGER, cancel_requested INTEGER NOT NULL DEFAULT 0,
			pid INTEGER, heartbeat_at INTEGER, model TEXT, model_source TEXT, error TEXT, draft_id TEXT,
			log_dir TEXT, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER, request TEXT);
		CREATE UNIQUE INDEX jobs_queued_service ON jobs(repo, number) WHERE kind != 'direct' AND status = 'queued';
		INSERT INTO jobs(id, kind, repo, number, status, draft_id, created_at)
			VALUES (1, 'direct', 'o/r', 1, 'done', 'old-draft', 1);
		CREATE TABLE pulls(repo TEXT NOT NULL, number INTEGER NOT NULL, title TEXT, author TEXT,
			author_association TEXT, html_url TEXT, head_sha TEXT, head_seen_at INTEGER, draft INTEGER,
			tracked INTEGER NOT NULL DEFAULT 0, eligible INTEGER NOT NULL DEFAULT 0,
			state TEXT NOT NULL, updated_at INTEGER, PRIMARY KEY(repo, number));
		CREATE TABLE etags(repo TEXT PRIMARY KEY, cache TEXT NOT NULL);
		CREATE TABLE service_state(key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO service_state VALUES ('paused', '1');
		CREATE TABLE pr_findings(repo TEXT NOT NULL, number INTEGER NOT NULL, finding_id TEXT NOT NULL,
			finding TEXT NOT NULL, status TEXT NOT NULL, comment_id INTEGER, posted_draft_id TEXT,
			last_checked_head TEXT, updated_at INTEGER NOT NULL, PRIMARY KEY(repo, number, finding_id));
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Run(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "no GitHub token found") {
		t.Fatalf("Run returned %v, want a missing-credentials error", err)
	}
	u.RawQuery = "mode=ro"
	checkSchema := func(want int) {
		t.Helper()
		db, err := sql.Open("sqlite", u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var version int
		if err := db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != want {
			t.Fatalf("on-disk schema = %d, %v; want %d", version, err, want)
		}
	}
	checkSchema(4)

	t.Setenv("GH_TOKEN", "test-token")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	ready := make(startupLog, 1)
	go func() { done <- Run(ctx, ready) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("timed out waiting for service")
	}
	client, err := api.DiscoverContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := client.Status(ctx); err != nil || status.SchemaVersion != store.SchemaVersion {
		t.Fatalf("schema after successful startup = %d, %v; want %d", status.SchemaVersion, err, store.SchemaVersion)
	}
	checkSchema(store.SchemaVersion)
	if draft, _, err := client.Draft(ctx, "old-draft"); err != nil || draft.Title != "V4 draft" {
		t.Fatalf("upgraded draft = %#v, %v", draft, err)
	}
	if job, err := client.Job(ctx, 1); err != nil || job.DraftID != "old-draft" || job.Status != store.JobStatusDone {
		t.Fatalf("upgraded job = %#v, %v", job, err)
	}
}

type serveLogWriter func([]byte) (int, error)

func (fn serveLogWriter) Write(p []byte) (int, error) { return fn(p) }

func TestServeStatusReadinessDuringStartup(t *testing.T) {
	for _, want := range []string{api.DaemonReady, api.DaemonRecoveryFailed} {
		t.Run(want, func(t *testing.T) {
			cache := t.TempDir()
			t.Cleanup(store.SetCacheDirForTest(cache))
			t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
			t.Setenv("GH_TOKEN", "test-token")

			db, err := store.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.SetPaused(true); err != nil {
				t.Fatal(err)
			}
			id, err := db.EnqueueJob(store.JobKindQueued, "o/r", 1, "head", `{"timeout":"not-a-duration"}`)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := db.ClaimNextJob(time.Now(), true); err != nil || !ok {
				t.Fatalf("seed running job: ok=%t, err=%v", ok, err)
			}
			if want == api.DaemonRecoveryFailed {
				path := filepath.Join(cache, "state", "margo.db")
				u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}
				raw, err := sql.Open("sqlite", u.String())
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if _, err := raw.Exec(`CREATE TRIGGER refuse_recovery BEFORE UPDATE ON jobs
					WHEN OLD.status = 'running' AND NEW.status = 'queued' BEGIN SELECT RAISE(FAIL, 'cannot recover'); END`); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			listening, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			logw := serveLogWriter(func(p []byte) (int, error) {
				if bytes.Contains(p, []byte("Margo service listening")) {
					close(listening)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return len(p), nil
			})
			go func() { done <- Run(ctx, logw) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			select {
			case <-listening:
			case <-ctx.Done():
				t.Fatal("service did not start listening")
			}
			client, err := api.DiscoverContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			status, err := client.Status(ctx)
			if err != nil || !status.Paused || status.Health == nil || status.Health.Readiness != api.DaemonStarting ||
				!status.Health.DiscoveryPaused || status.Health.LastSuccessfulPollAt != nil || status.Health.PollSummary != nil {
				t.Fatalf("starting status = %+v, health=%+v, err=%v", status, status.Health, err)
			}
			job, err := client.Job(ctx, id)
			if err != nil || job.Status != store.JobStatusRunning {
				t.Fatalf("pre-recovery job = %+v, err=%v", job, err)
			}
			close(release)
			for {
				status, err := client.Status(ctx)
				if err != nil || status.Health == nil {
					t.Fatalf("health unavailable after startup: %+v, err=%v", status, err)
				}
				if status.Health.Readiness == want {
					job, err := client.Job(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if want == api.DaemonRecoveryFailed && job.Status == store.JobStatusRunning ||
						want == api.DaemonReady && job.Status == store.JobStatusError {
						break
					}
				}
				select {
				case <-ctx.Done():
					t.Fatalf("startup or job did not settle: readiness=%q, want %q", status.Health.Readiness, want)
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	}
}

func TestRuntimeConfigKeepsLastValidSnapshotAndStartupIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	start := store.DefaultConfig()
	start.Model = "startup-model"
	start.GitHub.User = "startup-user"
	if err := store.SaveConfig(start); err != nil {
		t.Fatal(err)
	}
	_, revision, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	load, _, loadForPost := configLoaders(start, revision, &logs)
	path := filepath.Join(dir, "config.json")

	want := start
	assertConfig := func() {
		t.Helper()
		got, err := load()
		if err != nil || got.Model != want.Model || got.GitHub.User != want.GitHub.User {
			t.Fatalf("runtime config = %q, user = %q, err = %v; want %q, %q", got.Model, got.GitHub.User, err, want.Model, want.GitHub.User)
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertConfig()
	if _, err := loadForPost(); !errors.Is(err, store.ErrInvalidConfig) {
		t.Fatalf("auto-post accepted invalid config: %v", err)
	}
	assertConfig()
	if n := strings.Count(logs.String(), "using last valid configuration"); n != 1 {
		t.Fatalf("logged reload error %d times, want once", n)
	}

	next := start
	next.Model = "updated-model"
	next.GitHub.User = "saved-user"
	if err := store.SaveConfig(next); err != nil {
		t.Fatal(err)
	}
	want.Model = next.Model
	assertConfig()
	if cfg, err := loadForPost(); err != nil || cfg.Model != next.Model || cfg.GitHub.User != start.GitHub.User {
		t.Fatalf("auto-post config after recovery: %#v, %v", cfg, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertConfig()
	if _, err := loadForPost(); err == nil {
		t.Fatal("auto-post accepted a missing config")
	}

	if err := os.WriteFile(path, []byte(`{"model":"invalid-model","watch":{"interval":"bad"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertConfig()
}

func TestRuntimeConfigAllowsMissingFileUntilFirstSave(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	start, revision, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	load, _, _ := configLoaders(start, revision, &logs)
	if cfg, err := load(); err != nil || cfg.Plan != start.Plan || logs.Len() != 0 {
		t.Fatalf("load before first save: %#v, %v, logs %q", cfg, err, logs.String())
	}
	start.Model = "first-model"
	if err := store.SaveConfig(start); err != nil {
		t.Fatal(err)
	}
	if cfg, err := load(); err != nil || cfg.Model != start.Model {
		t.Fatalf("load after first save: %#v, %v", cfg, err)
	}
	if err := os.Remove(filepath.Join(dir, "config.json")); err != nil {
		t.Fatal(err)
	}
	if cfg, err := load(); err != nil || cfg.Model != start.Model {
		t.Fatalf("load after deletion: %#v, %v", cfg, err)
	}
}

func TestConfigAPIDoesNotOfferDefaultsAfterConfigDisappears(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	load, file, _ := configLoaders(store.DefaultConfig(), store.MissingConfigRevision, io.Discard)
	state := t.TempDir()
	_, stop, err := api.ListenIn(ctx, api.NewServer(db, nil, load, file), "", state)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := api.DiscoverIn(state)
	if err != nil {
		t.Fatal(err)
	}
	firstRun, err := client.Config(ctx)
	if err != nil || firstRun.Revision != store.MissingConfigRevision {
		t.Fatalf("GET before first save: %#v, %v", firstRun, err)
	}
	cfg := firstRun.Config
	cfg.Watch.AutoPost = true
	cfg.GitHub.User = "saved-user"
	saved, err := client.SaveConfig(ctx, cfg, firstRun.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := load(); err != nil || !applied.Watch.AutoPost {
		t.Fatalf("runtime did not load the saved setting: %#v, %v", applied, err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var apiErr *api.Error
	missing, err := client.Config(ctx)
	if err != nil || missing.Revision != store.MissingConfigRevision || !missing.Config.Watch.AutoPost || missing.Config.GitHub.User != "saved-user" {
		t.Fatalf("GET after deletion: %#v, %v", missing, err)
	}
	if _, err := client.SaveConfig(ctx, saved.Config, saved.Revision); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("PUT with the deleted file's revision: got %v, want 409", err)
	}
	if applied, err := load(); err != nil || !applied.Watch.AutoPost {
		t.Fatalf("runtime lost the retained setting: %#v, %v", applied, err)
	}
	if _, err := client.SaveConfig(ctx, missing.Config, missing.Revision); err != nil {
		t.Fatal(err)
	}
	if restored, err := client.Config(ctx); err != nil || !restored.Config.Watch.AutoPost || restored.Revision == store.MissingConfigRevision {
		t.Fatalf("GET after restoring the config: %#v, %v", restored, err)
	}
}

func TestConfigAPIAllowsRepairingInvalidFile(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	load, file, _ := configLoaders(store.DefaultConfig(), store.MissingConfigRevision, io.Discard)
	state := t.TempDir()
	_, stop, err := api.ListenIn(ctx, api.NewServer(db, nil, load, file), "", state)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := api.DiscoverIn(state)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var apiErr *api.Error
	unbacked, err := client.Config(ctx)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || unbacked.Revision != "" {
		t.Fatalf("GET invalid config before first save: %#v, %v", unbacked, err)
	}
	if _, err := client.SaveConfig(ctx, store.DefaultConfig(), unbacked.Revision); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("PUT without a recovery revision: got %v, want 409", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	good, err := client.SaveConfig(ctx, cfg, store.MissingConfigRevision)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"idle_timeout":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid, err := client.Config(ctx)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || invalid.Revision == "" ||
		invalid.Revision == good.Revision || !invalid.Config.Watch.AutoPost {
		t.Fatalf("GET invalid config: %#v, %v", invalid, err)
	}
	if _, err := client.SaveConfig(ctx, cfg, good.Revision); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("PUT with stale revision: got %v, want 409", err)
	}
	if _, err := client.SaveConfig(ctx, invalid.Config, invalid.Revision); err != nil {
		t.Fatalf("repair config: %v", err)
	}
	if repaired, err := client.Config(ctx); err != nil || repaired.Revision != good.Revision {
		t.Fatalf("GET repaired config: %#v, %v", repaired, err)
	}
}
