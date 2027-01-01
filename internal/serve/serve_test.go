package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/state/legacy/legacytest"
	"github.com/klarkxy/margo/internal/store"
)

func TestWatchIdentityDoesNotInventABotOrMissingMatches(t *testing.T) {
	cfg := store.Config{}
	cfg.GitHub.User = "named-account"
	var log strings.Builder
	logWatchIdentity(&log, cfg, "verified-user")
	if log.Len() != 0 {
		t.Fatalf("routes-only setup emitted a legacy warning: %q", log.String())
	}
	cfg.Watch.Who = "mine"
	logWatchIdentity(&log, cfg, "verified-user")
	if !strings.Contains(log.String(), "verified-user") || strings.Contains(log.String(), "matches nothing") {
		t.Fatal(log.String())
	}
	log.Reset()
	cfg.Watch.Who = "all"
	logWatchIdentity(&log, cfg, "verified-user")
	if log.Len() != 0 {
		t.Fatalf("all-author rule wrongly restricted: %q", log.String())
	}
}

func TestDaemonSmoke(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"github":{"user":"smoke-bot"},"model":"m","watch":{"who":"all"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	verified := make(chan struct{})
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls/1" {
			select {
			case <-verified:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`)
			return
		}
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"login":"smoke-bot"}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(github.Close)
	newGitHub := func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: github.URL, Token: "fake", HTTP: github.Client()}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	executor := enginetest.NewExecutor()
	daemonCtx, cancelDaemon := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = run(daemonCtx, io.Discard, newGitHub, executor)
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
	var client *api.Client
	for {
		c, err := api.DiscoverContext(ctx)
		if err == nil {
			client = c
			break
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
	if err := run(ctx, io.Discard, newGitHub, executor); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("run second instance: %v, want %v", err, ErrAlreadyRunning)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := client.Status(ctx)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		if status.Readiness == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("readiness stayed %q", status.Readiness)
		}
		time.Sleep(20 * time.Millisecond)
	}
	key, id, err := client.RequestReview(ctx, "o/r#1", state.ReviewParams{}, "")
	if err != nil {
		t.Fatalf("request review: %v", err)
	}
	if key.Number != 1 {
		t.Fatalf("review key: %v", key)
	}
	if id != "" {
		t.Fatal("manual review started before verification")
	}
	close(verified)
	select {
	case a := <-executor.Started:
		if a.ID == "" || a.PR != key || a.Head != "abc" {
			t.Fatalf("unexpected attempt %+v", a)
		}
	case <-ctx.Done():
		t.Fatal("verified manual review did not start")
	}
}

func TestRunMirrorsServiceLogsIntoStateDirServeLog(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	stateDir := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"model":"m","watch":{"who":"all"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	newGitHub := func(context.Context, string) (*gh.Client, error) {
		return nil, errors.New("no GitHub token")
	}
	daemonCtx, cancelDaemon := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- run(daemonCtx, io.Discard, newGitHub, enginetest.NewExecutor()) }()
	t.Cleanup(func() {
		cancelDaemon()
		err := <-done
		_ = err
	})

	logPath := filepath.Join(stateDir, "serve.log")
	deadline := time.Now().Add(15 * time.Second)
	for {
		data, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(data), "Margo service listening on") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve.log never recorded the listening line; last read error: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "Margo service listening on"); n != 1 {
		t.Fatalf("serve.log holds %d listening lines, want 1:\n%s", n, data)
	}
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func buildLegacyDB(t *testing.T, stateDir string) {
	t.Helper()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	legacytest.CreateFixtureDB(t, filepath.Join(stateDir, "margo.db"))
	raw, err := sql.Open("sqlite", filepath.Join(stateDir, "margo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	base := time.Now().Add(-time.Hour)
	draft := store.Draft{ID: "testrepo-1-aaaaaaa-1", Owner: "TestOwner", Repo: "TestRepo", Number: 1, Title: "t1", Status: store.DraftOpen, CreatedAt: base,
		Findings: []finding.Finding{}, RetryDrops: []string{}}
	data, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		draft.ID, "testowner", "testrepo", 1, "aaaaaaa1", store.DraftOpen, 0, ms(base), string(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO jobs(id, kind, repo, number, head_sha, status, stage, error, model, model_source, draft_id, log_dir, created_at, started_at, finished_at, request) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "watch", "testowner/testrepo", 1, "aaaaaaa1", "done", "save", nil, "m1", "config", draft.ID, "/logs/1", ms(base), ms(base.Add(time.Minute)), ms(base.Add(2*time.Minute)), ""); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
}

func testLogf(lines *[]string) func(string, ...any) {
	return func(format string, args ...any) {
		*lines = append(*lines, fmt.Sprintf(format, args...))
	}
}

func migrateStateDir(t *testing.T) string {
	t.Helper()
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	return t.TempDir()
}

func TestMigrateLegacyFirstImport(t *testing.T) {
	stateDir := migrateStateDir(t)
	buildLegacyDB(t, stateDir)
	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "imported legacy state:") || !strings.Contains(joined, "1 PR docs") || !strings.Contains(joined, "1 drafts") || !strings.Contains(joined, "1 attempts") {
		t.Fatalf("import log line missing: %q", joined)
	}
	for _, gone := range []string{"import-in-progress", "margo.db"} {
		if _, err := os.Stat(filepath.Join(stateDir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s still present: %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "margo.db.migrated")); err != nil {
		t.Errorf("migrated db missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "format.json")); err != nil {
		t.Errorf("format.json missing: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "prs"))
	if err != nil || len(entries) == 0 {
		t.Errorf("prs docs missing: %v", err)
	}
	lines = nil
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if strings.Contains(line, "imported legacy state") {
			t.Fatalf("re-imported on second call: %q", line)
		}
	}
}

func TestMigrateLegacyCrashRecoveryReimports(t *testing.T) {
	stateDir := migrateStateDir(t)
	buildLegacyDB(t, stateDir)
	if err := os.MkdirAll(filepath.Join(stateDir, "prs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "prs", "bogus.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "format.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "import-in-progress"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "prs", "bogus.json")); !os.IsNotExist(err) {
		t.Fatalf("partial import not cleaned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "import-in-progress")); !os.IsNotExist(err) {
		t.Fatalf("marker not removed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "prs"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("re-import produced no docs: %v", err)
	}
}

func TestMigrateLegacyMarkerWithoutDB(t *testing.T) {
	stateDir := migrateStateDir(t)
	if err := os.WriteFile(filepath.Join(stateDir, "import-in-progress"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"wal", "shm"} {
		if err := os.WriteFile(filepath.Join(stateDir, "margo.db-"+suffix), []byte(suffix), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "import-in-progress")); !os.IsNotExist(err) {
		t.Fatalf("marker not removed: %v", err)
	}
	for _, suffix := range []string{"wal", "shm"} {
		if _, err := os.Stat(filepath.Join(stateDir, "margo.db-"+suffix)); !os.IsNotExist(err) {
			t.Fatalf("orphan %s left in place: %v", suffix, err)
		}
		matches, err := filepath.Glob(filepath.Join(stateDir, "margo.db.migrated-orphan-*-"+suffix))
		if err != nil || len(matches) != 1 {
			t.Fatalf("orphan %s rename missing: %v %v", suffix, matches, err)
		}
	}
	if !strings.Contains(strings.Join(lines, "\n"), "renamed orphaned legacy database") {
		t.Fatalf("missing orphan log: %q", lines)
	}

}

func TestMigrateLegacyStrayDBIgnored(t *testing.T) {
	stateDir := migrateStateDir(t)
	buildLegacyDB(t, stateDir)
	if err := os.WriteFile(filepath.Join(stateDir, "format.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(stateDir, "format.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "legacy margo.db ignored") {
		t.Fatalf("missing ignored notice: %q", joined)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "margo.db")); err != nil {
		t.Errorf("stray db should be left in place: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(stateDir, "format.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("v2 data touched by ignored-db path")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "margo.db.migrated")); !os.IsNotExist(err) {
		t.Errorf("db must not be renamed when ignored: %v", err)
	}
}

func TestMigrateLegacyMigratedNameCollision(t *testing.T) {
	stateDir := migrateStateDir(t)
	buildLegacyDB(t, stateDir)
	if err := os.WriteFile(filepath.Join(stateDir, "margo.db.migrated"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(stateDir, "margo.db.migrated-*"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("suffixed migrated name missing: %v %v", matches, err)
	}
}

func TestMigrateLegacyUnknownLayoutDoesNotWipeOnRetry(t *testing.T) {
	stateDir := migrateStateDir(t)
	buildLegacyDB(t, stateDir)
	prsDir := filepath.Join(stateDir, "prs")
	if err := os.MkdirAll(prsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(prsDir, "o~r~99.json")
	if err := os.WriteFile(sentinel, []byte(`{"repo":"o/r","number":99,"drafts":[],"findings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for attempt := 1; attempt <= 2; attempt++ {
		err := migrateLegacy(context.Background(), stateDir, testLogf(&lines))
		if !errors.Is(err, state.ErrUnknownLayout) {
			t.Fatalf("attempt %d err = %v, want state.ErrUnknownLayout", attempt, err)
		}
		if _, statErr := os.Stat(filepath.Join(stateDir, "import-in-progress")); !os.IsNotExist(statErr) {
			t.Fatalf("attempt %d planted import-in-progress on unknown layout: %v", attempt, statErr)
		}
		if _, statErr := os.Stat(sentinel); statErr != nil {
			t.Fatalf("attempt %d wiped existing v2 PR file: %v", attempt, statErr)
		}
	}
}

func TestMigrateLegacyWALModeAndSidecarCollision(t *testing.T) {
	stageDir := t.TempDir()
	stageDB := filepath.Join(stageDir, "margo.db")
	legacytest.CreateFixtureDB(t, stageDB)
	raw, err := sql.Open("sqlite", stageDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	draft := store.Draft{ID: "walrepo-1-aaaaaaa-1", Owner: "WalOwner", Repo: "WalRepo", Number: 1, Title: "wal", Status: store.DraftOpen, CreatedAt: base,
		Findings: []finding.Finding{}, RetryDrops: []string{}}
	data, err := json.Marshal(draft)
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'walowner', 'walrepo', 1, 'aaaaaaa1', ?, 0, ?, ?)`,
		draft.ID, store.DraftOpen, ms(base), string(data)); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at) VALUES (1, 'watch', 'walowner/walrepo', 1, 'aaaaaaa1', 'done', ?, ?, ?)`,
		ms(base), ms(base.Add(time.Minute)), ms(base.Add(2*time.Minute))); err != nil {
		raw.Close()
		t.Fatal(err)
	}

	stateDir := migrateStateDir(t)
	dbBytes, err := os.ReadFile(stageDB)
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	walBytes, err := os.ReadFile(stageDB + "-wal")
	if err != nil || len(walBytes) == 0 {
		raw.Close()
		t.Fatalf("expected non-empty staging -wal: len=%d err=%v", len(walBytes), err)
	}
	_ = raw.Close()

	if err := os.WriteFile(filepath.Join(stateDir, "margo.db"), dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "margo.db-wal"), walBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "margo.db.migrated-wal"), []byte("prior-wal"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lines []string
	if err := migrateLegacy(context.Background(), stateDir, testLogf(&lines)); err != nil {
		t.Fatalf("WAL migrateLegacy failed: %v", err)
	}
	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	doc, found, err := st.LoadPR(state.NewPRKey("walowner", "walrepo", 1))
	if err != nil || !found || len(doc.Drafts) != 1 || doc.Drafts[0].ID != draft.ID {
		t.Fatalf("WAL draft not imported: found=%v err=%v doc=%+v", found, err, doc)
	}
	for _, gone := range []string{"margo.db", "margo.db-wal", "margo.db-shm", "import-in-progress"} {
		if _, err := os.Stat(filepath.Join(stateDir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s left behind after WAL migration: %v", gone, err)
		}
	}
	priorWal, err := os.ReadFile(filepath.Join(stateDir, "margo.db.migrated-wal"))
	if err != nil || string(priorWal) != "prior-wal" {
		t.Errorf("existing margo.db.migrated-wal clobbered: %q %v", priorWal, err)
	}
	matches, err := filepath.Glob(filepath.Join(stateDir, "margo.db.migrated-*-wal"))
	if err != nil || len(matches) != 1 {
		t.Errorf("expected suffixed -wal migration artifact, got %v %v", matches, err)
	}
}

func TestConfigLoadersRaw(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	rawContent := `{"model":"m","unknown_setting":true}`
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(rawContent), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	_, configFile, _ := configLoaders(cfg, rev, io.Discard)
	if configFile.Raw == nil {
		t.Fatal("configFile.Raw is nil")
	}
	got, err := configFile.Raw()
	if err != nil {
		t.Fatalf("configFile.Raw() err: %v", err)
	}
	if string(got) != rawContent {
		t.Fatalf("configFile.Raw() = %q, want %q", got, rawContent)
	}
	unknown, err := store.UnknownConfigKeys(got)
	if err != nil || len(unknown) != 1 || unknown[0].Path != "unknown_setting" {
		t.Fatalf("UnknownConfigKeys = %+v, %v", unknown, err)
	}
}

func TestConfigLoadersRetainCommittedRemovalAfterCleanupFailure(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "removed", BaseURL: "https://test.invalid/v1"}}
	rev, err := store.SaveConfigAtRevision(cfg, store.MissingConfigRevision)
	if err != nil {
		t.Fatal(err)
	}
	load, file, _ := configLoaders(cfg, rev, io.Discard)
	next := cfg
	next.Providers = nil
	calls := 0
	saved, pending, err := file.SaveWithProviderCleanup(next, rev, func(name string) error {
		calls++
		if name != "removed" {
			t.Fatal("wrong provider")
		}
		return errors.New("mock credential store locked")
	})
	if err != nil || pending == nil || calls != 1 || saved == rev {
		t.Fatalf("save outcome: %v %v %d", err, pending, calls)
	}
	path, _ := store.ConfigPath()
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	active, err := load()
	if err != nil || len(active.Providers) != 0 {
		t.Fatal("runtime rolled back a committed removal", err)
	}
	_, _, activeRev, err := file.LoadSnapshot()
	if !errors.Is(err, store.ErrInvalidConfig) || activeRev != saved {
		t.Fatalf("last good revision %q %v", activeRev, err)
	}
	if err := pending.Retry(); !errors.Is(err, store.ErrConfigConflict) || calls != 1 {
		t.Fatal("retried a superseded removal", err)
	}
}

func TestConfigLoadersDuringAtomicReplacement(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	configs := [2]store.Config{store.DefaultConfig(), store.DefaultConfig()}
	versions := map[string]string{}
	contents := map[string]bool{}
	revision := store.MissingConfigRevision
	for i, name := range []string{"first", "second"} {
		configs[i].Model = name
		configs[i].GitHub.User = "disk-" + name
		next, err := store.SaveConfigAtRevision(configs[i], revision)
		if err != nil {
			t.Fatal(err)
		}
		revision = next
		versions[next] = name
		data, err := store.ReadConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		contents[string(data)] = true
	}
	_, file, strict, autoPost := configLoadersWithGitHub(configs[1], revision, io.Discard, func() store.GitHubConfig {
		return store.GitHubConfig{User: "verified"}
	})

	// Observe both revisions while the writer is active, then race the
	// remaining raw, snapshot and strict reads against independent saves.
	written := make(chan struct{}, 2)
	advance := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		defer close(written)
		current := revision
		for i := range 16 {
			next, err := store.SaveConfigAtRevision(configs[i%2], current)
			if err != nil {
				done <- err
				return
			}
			current = next
			if i < 2 {
				written <- struct{}{}
				<-advance
			}
		}
		done <- nil
	}()
	defer func() {
		close(advance)
		if err := <-done; err != nil {
			t.Errorf("atomic save: %v", err)
		}
	}()
	for i := range 64 {
		if i < 2 {
			if _, ok := <-written; !ok {
				return // The deferred check reports the writer's error.
			}
		}
		cfg, rev, active, err := file.LoadSnapshot()
		if err != nil || rev != active || versions[rev] != cfg.Model || cfg.GitHub.User != "disk-"+cfg.Model {
			t.Fatalf("snapshot: model=%q user=%q rev=%q active=%q err=%v", cfg.Model, cfg.GitHub.User, rev, active, err)
		}
		raw, err := file.Raw()
		if err != nil || !contents[string(raw)] {
			t.Fatalf("incomplete raw config: %d bytes, %v", len(raw), err)
		}
		live, err := strict()
		if err != nil || live.GitHub.User != "verified" {
			t.Fatalf("strict load: user=%q err=%v", live.GitHub.User, err)
		}
		autoCfg, diskUser, err := autoPost()
		if err != nil || autoCfg.GitHub.User != "verified" || diskUser != "disk-"+autoCfg.Model {
			t.Fatalf("auto-post load: active=%q disk=%q model=%q err=%v", autoCfg.GitHub.User, diskUser, autoCfg.Model, err)
		}
		if i < 2 {
			if cfg.Model != configs[i].Model {
				t.Fatalf("observed %q after writing %q", cfg.Model, configs[i].Model)
			}
			advance <- struct{}{}
		}
	}
}

func TestConfigReloadKeepsLastGoodWhenProviderReferenceBreaks(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	valid := `{"model_selections_migrated":true,"model":"upstream/model","providers":[{"name":"upstream","base_url":"https://upstream.example/v1"}]}`
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	startup, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	loadRuntime, file, loadForPost := configLoaders(startup, rev, io.Discard)
	broken := `{"model_selections_migrated":true,"model":"upstream/model"}`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadRuntime(); err != nil || len(got.Providers) != 1 {
		t.Fatalf("runtime lost last good config: %v, %v", got, err)
	}
	got, brokenRev, err := file.Load()
	if !errors.Is(err, store.ErrInvalidConfig) || brokenRev == rev || len(got.Providers) != 1 {
		t.Fatalf("config view = %v, revision %q, error %v", got, brokenRev, err)
	}
	if _, err := loadForPost(); !errors.Is(err, store.ErrInvalidConfig) {
		t.Fatalf("strict reload should reject broken reference: %v", err)
	}
	if _, err := file.Save(startup, brokenRev); err != nil {
		t.Fatalf("repair did not save: %v", err)
	}
	if _, err := loadForPost(); err != nil {
		t.Fatalf("strict reload did not recover: %v", err)
	}
}

func TestDiscovery_T06LegacyIssuesStayEditable(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	raw := `{"watch":{"owners":["acme","a,b"],"authors":["OWNER"," MEMBER "]},"repos":[{"name":" ACME/R ","watch":true},{"path":"a"},{"name":"acme/r","watch_mode":"exclude"},{"path":"b"}]}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	_, file, _ := configLoaders(cfg, rev, io.Discard)
	active, version, err := file.LoadActive()
	if err != nil || version != rev || len(store.ConfigIssues(active)) != 4 {
		t.Fatal(active, version, err)
	}
	if s, err := store.ResolveWatch(active); err != nil || len(s.Authors) != 0 {
		t.Fatal("unconfirmed roles were allowed", s, err)
	}
	if _, err = file.Save(cfg, rev); !errors.Is(err, store.ErrInvalidConfig) {
		t.Fatal("accepted duplicates")
	}
	if got, err := file.Raw(); err != nil || string(got) != raw {
		t.Fatal("changed on load or failed save", err)
	}
	cfg.Repos = cfg.Repos[:1]
	cfg.Watch.Authors = nil
	cfg.Watch.Owners = []string{"acme"}
	next, err := file.Save(cfg, rev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	fallback, disk, version, err := file.LoadSnapshot()
	if err == nil || disk == version || version != next || len(fallback.Repos) != 1 {
		t.Fatal("fallback revision", disk, version, err)
	}
}

func TestDaemonStartsWithoutGitHubCredentialsAndHotSwapsOnLogin(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"model":"m","watch":{"who":"all"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" && r.Header.Get("Authorization") == "Bearer gho_live_bot" {
			fmt.Fprint(w, `{"login":"live-bot"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"Bad credentials"}`)
	}))
	t.Cleanup(github.Close)

	newGitHub := func(ctx context.Context, user string) (*gh.Client, error) {
		if strings.TrimSpace(user) == "" {
			return nil, errors.New("no GitHub token found")
		}
		tok, _, err := gh.ResolveTokenForUser(ctx, user)
		if err != nil {
			return nil, err
		}
		return &gh.Client{BaseURL: github.URL, Token: tok, HTTP: github.Client(), User: user}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	executor := enginetest.NewExecutor()
	daemonCtx, cancelDaemon := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = run(daemonCtx, io.Discard, newGitHub, executor)
	}()
	t.Cleanup(func() {
		cancelDaemon()
		<-done
		if runErr != nil {
			t.Fatalf("daemon shutdown: %v", runErr)
		}
	})

	var client *api.Client
	for {
		c, err := api.DiscoverContext(ctx)
		if err == nil {
			client = c
			break
		}
		if !errors.Is(err, api.ErrNotRunning) {
			t.Fatalf("discover daemon: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := client.GitHubIdentity(ctx); err == nil {
		t.Fatal("expected unverified GitHubIdentity before login")
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"model":"m","watch":{"who":"all"},"github":{"user":"live-bot","accounts":["live-bot"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Store token in Margo's keyring and activate via SelectGitHubAccount without restarting serve.
	if err := secretSetGitHubForServeTest("live-bot", "gho_live_bot"); err != nil {
		t.Fatal(err)
	}
	st, err := client.SelectGitHubAccount(ctx, "live-bot")
	if err != nil {
		t.Fatalf("SelectGitHubAccount: %v", err)
	}
	if st.VerifiedLogin != "live-bot" || st.ActiveUser != "live-bot" || st.RestartRequired {
		t.Fatalf("live-switched status = %+v", st)
	}
	login, err := client.GitHubIdentity(ctx)
	if err != nil || login != "live-bot" {
		t.Fatalf("GitHubIdentity after hot-swap = %q, %v", login, err)
	}
}

func TestDaemonSeedsVerifiedStartupLoginIntoEngine(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	stateDir := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"github":{"user":"smoke-bot"},"model":"m","repos":[{"name":"o/slow","watch":true}],"watch":{"who":"all"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pollBlocked := make(chan struct{})
	releasePoll := make(chan struct{})
	var markBlocked sync.Once
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"smoke-bot"}`)
		case "/repos/o/slow/pulls":
			markBlocked.Do(func() { close(pollBlocked) })
			select {
			case <-releasePoll:
				fmt.Fprint(w, `[]`)
			case <-r.Context().Done():
			}
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"smoke-bot"},"repository":{"nameWithOwner":"o/slow","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(releasePoll)
		github.Close()
	})
	newGitHub := func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: github.URL, Token: "fake", HTTP: github.Client(), User: "smoke-bot"}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	executor := enginetest.NewExecutor()
	daemonCtx, cancelDaemon := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = run(daemonCtx, io.Discard, newGitHub, executor)
	}()
	t.Cleanup(func() {
		cancelDaemon()
		<-done
		if runErr != nil {
			t.Fatalf("daemon shutdown: %v", runErr)
		}
	})

	var client *api.Client
	for {
		c, err := api.DiscoverContext(ctx)
		if err == nil {
			client = c
			break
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

	select {
	case <-pollBlocked:
	case <-ctx.Done():
		t.Fatal("initial poll never reached /repos/o/slow/pulls")
	}

	key, _, err := client.RequestReview(ctx, "o/r#1", state.ReviewParams{}, "cli")
	if err != nil {
		t.Fatalf("RequestReview: %v", err)
	}
	var startedID string
	select {
	case a := <-executor.Started:
		startedID = a.ID
		if a.Me != "smoke-bot" {
			t.Fatalf("request binding used %q instead of the verified startup login", a.Me)
		}
	case <-ctx.Done():
		t.Fatal("manual review did not start while initial poll was blocked")
	}

	pull, err := client.PR(ctx, key)
	if err != nil {
		t.Fatalf("PR: %v", err)
	}
	if pull.Running == nil || pull.Current == nil || pull.Current.State != "running" {
		t.Fatalf("expected running current state before first poll completes: running=%+v current=%+v", pull.Running, pull.Current)
	}

	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var startedLogin string
	if _, err := st.ScanAttempts(func(ev state.AttemptEvent) error {
		if ev.Ev == state.EvStarted && ev.ID == startedID {
			startedLogin = ev.Login
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if startedLogin != "smoke-bot" {
		t.Fatalf("started event login = %q, want %q", startedLogin, "smoke-bot")
	}
}
