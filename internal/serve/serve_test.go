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

func TestDaemonSmoke(t *testing.T) {
	configDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"github":{"user":"smoke-bot"},"model":"m","watch":{"who":"all"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	// A second instance must refuse on the lock.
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
	if id == "" {
		t.Error("manual review did not start an attempt immediately")
	}
}

func ms(t time.Time) int64 { return t.UnixMilli() }

// buildLegacyDB creates a schema-versioned legacy margo.db inside stateDir
// with one open draft and one finished job, then closes it.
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
	// Second call is a no-op: the migrated DB is ignored, v2 files untouched.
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
	// Simulate a crashed import: marker present, partial v2 files.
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
	// Simulate post-migration state: format.json exists, stray db reappears.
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
