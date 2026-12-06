package serve

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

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
	load := runtimeConfigLoader(start, revision, &logs)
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

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertConfig()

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
	load := runtimeConfigLoader(start, revision, &logs)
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
