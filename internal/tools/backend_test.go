package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
)

func TestLocalBackendReadBaseAndPreloadRejectDeniedPaths(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "ok.go", "package p\n")
	writeFile(t, dir, ".env", "SECRET=1\n")
	writeFile(t, dir, "config/secret.txt", "TOP_SECRET\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	baseSHA := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	b := NewLocalBackend(dir, dir, baseSHA, true, []string{"config/secret.txt"})
	ctx := t.Context()

	blob, err := b.ReadBase(ctx, "ok.go")
	if err != nil || blob.Content != "package p\n" {
		t.Fatalf("ReadBase(ok.go) = (%+v, %v), want content", blob, err)
	}

	for _, denied := range []string{".env", "config/secret.txt", "../outside", "/abs/path"} {
		if got, err := b.ReadBase(ctx, denied); err == nil {
			t.Fatalf("ReadBase(%q) unexpectedly succeeded: %+v", denied, got)
		} else if !isPolicyError(err) {
			t.Fatalf("ReadBase(%q) expected policy error, got %v", denied, err)
		}
	}

	preloader, ok := b.(baseCachePreloader)
	if !ok {
		t.Fatal("localBackend must implement baseCachePreloader")
	}
	cache := newFileReadCache()
	errs := preloader.preloadBaseInto(ctx, cache, []string{"ok.go", ".env", "config/secret.txt", "../outside"})
	if errs["ok.go"] != nil {
		t.Fatalf("expected ok.go preload to succeed, got %v", errs["ok.go"])
	}
	if cached, ok := cache.getBase("ok.go"); !ok || cached != "package p\n" {
		t.Fatalf("expected ok.go cached in fileReadCache, got (%q, %v)", cached, ok)
	}
	for _, denied := range []string{".env", "config/secret.txt", "../outside"} {
		if errs[denied] == nil || !isPolicyError(errs[denied]) {
			t.Fatalf("preloadBaseInto(%q) expected policy error, got %v", denied, errs[denied])
		}
		if _, leaked := cache.getBase(denied); leaked {
			t.Fatalf("denied path %q leaked into fileReadCache", denied)
		}
	}
}

type customNonFrozenBackend struct {
	reads atomic.Int32
	files map[string]FileBlob
}

func (b *customNonFrozenBackend) Name() string { return "custom" }
func (b *customNonFrozenBackend) Identity() codefs.Identity {
	return codefs.Identity{Backend: "custom"}
}
func (b *customNonFrozenBackend) IsFrozen() bool { return false }
func (b *customNonFrozenBackend) ReadHead(_ context.Context, rel string) (FileBlob, error) {
	b.reads.Add(1)
	blob, ok := b.files[rel]
	if !ok {
		return FileBlob{}, os.ErrNotExist
	}
	return blob, nil
}
func (b *customNonFrozenBackend) ReadBase(context.Context, string) (FileBlob, error) {
	return FileBlob{}, os.ErrNotExist
}
func (b *customNonFrozenBackend) FindFiles(context.Context, string) ([]string, error) {
	return nil, nil
}
func (b *customNonFrozenBackend) FindBaseFiles(context.Context, string) ([]string, error) {
	return nil, nil
}
func (b *customNonFrozenBackend) Grep(context.Context, GrepRequest) ([]GrepMatch, error) {
	return nil, nil
}
func (b *customNonFrozenBackend) GrepBase(context.Context, GrepRequest) ([]GrepMatch, error) {
	return nil, nil
}

func TestHeadBlobSkipsLocalRecheckForCustomNonFrozenBackendWithEmptyRepoDir(t *testing.T) {
	backend := &customNonFrozenBackend{
		files: map[string]FileBlob{
			"hello.go": {Content: "package hello\n", Size: 14},
		},
	}
	env := Env{FS: backend}.WithReadCache()
	readTool := All(env)[0]
	args := json.RawMessage(`{"path":"hello.go"}`)

	out1, err := readTool.Call(t.Context(), args)
	if err != nil || !strings.Contains(out1, "package hello") {
		t.Fatalf("first read failed: out=%q err=%v", out1, err)
	}
	out2, err := readTool.Call(t.Context(), args)
	if err != nil || out2 != out1 {
		t.Fatalf("second cached read failed for custom non-frozen backend: out=%q err=%v", out2, err)
	}
	if got := backend.reads.Load(); got != 1 {
		t.Fatalf("expected 1 backend ReadHead call (second served from cache), got %d", got)
	}
}

func TestHeadBlobRechecksSymlinkForLiveLocalBackend(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(repo, "swap.txt")
	if err := os.WriteFile(target, []byte("safe\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := Env{
		RepoDir:  repo,
		Worktree: true,
		FS:       NewLocalBackend(repo, repo, "", true, nil),
	}.WithReadCache()
	readTool := All(env)[0]
	args := json.RawMessage(`{"path":"swap.txt"}`)

	if out, err := readTool.Call(t.Context(), args); err != nil || !strings.Contains(out, "safe") {
		t.Fatalf("initial read failed: out=%q err=%v", out, err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if out, err := readTool.Call(t.Context(), args); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected cached read to recheck symlink and reject escape, got out=%q err=%v", out, err)
	}
}
