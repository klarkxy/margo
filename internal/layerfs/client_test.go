package layerfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Re-exec the test binary as a standalone CLI, including on Windows.
func init() {
	if os.Getenv("MARGO_LAYERFS_CLIENT_STUB") != "1" {
		return
	}
	args := os.Args[1:]
	if prefix := os.Getenv("MARGO_EXPECT_PREFIX"); prefix != "" {
		wantPrefix := strings.Split(prefix, " ")
		if len(args) < len(wantPrefix) || strings.Join(args[:len(wantPrefix)], " ") != prefix {
			os.Exit(2)
		}
		args = args[len(wantPrefix):]
	}
	if len(args) == 0 || args[len(args)-1] != "--json" || os.Getenv("LAYERFS_CALLER") != "margo" {
		os.Exit(2)
	}
	if os.Getenv("MARGO_EXPECT_ROOT_UNSET") == "1" {
		if _, set := os.LookupEnv("LAYERFS_ROOT"); set {
			os.Exit(2)
		}
	} else if os.Getenv("LAYERFS_ROOT") != os.Getenv("MARGO_EXPECT_ROOT") {
		os.Exit(2)
	}
	switch strings.Join(args[:len(args)-1], " ") {
	case "--version":
		fmt.Printf(`{"version":%q}`, os.Getenv("MARGO_STUB_VERSION"))
	case "home get":
		if os.Getenv("MARGO_EXTERNAL") == "" {
			os.Exit(2)
		}
		fmt.Print(`{"state":"Ready"}`)
	case "home init", "store create margo":
		if os.Getenv("MARGO_EXTERNAL") != "" {
			os.Exit(2)
		}
		fmt.Print("{}")
	case "busy":
		fmt.Fprint(os.Stderr, `{"error":"Busy","message":"locked","fix":"retry","detail":{"id":1}}`)
		os.Exit(125)
	case "missing127":
		os.Exit(127)
	case "oversize":
		fmt.Fprint(os.Stderr, strings.Repeat("x", 70000))
		fmt.Print("{}")
	case "bad":
		fmt.Print("{}{}")
	case "wait":
		time.Sleep(time.Minute)
	case "file apply":
		io.Copy(os.Stdout, os.Stdin)
	default:
		if len(args) != 5 || strings.Join(args[:3], " ") != "project init margo/test" {
			os.Exit(2)
		}
		items, err := os.ReadDir(args[3])
		if err != nil || len(items) != 0 {
			os.Exit(2)
		}
		fmt.Print("{}")
	}
	os.Exit(0)
}

func TestClientCLI(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	for _, key := range []string{"LOCALAPPDATA", "XDG_CACHE_HOME", "HOME"} {
		t.Setenv(key, cache)
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARGO_LAYERFS_CLIENT_STUB", "1")
	t.Setenv("MARGO_STUB_VERSION", "2.0.0")
	t.Setenv("MARGO_EXTERNAL", "")
	t.Setenv("LAYERFS_CALLER", "other")
	t.Setenv("LAYERFS_ROOT", "other")
	t.Setenv("MARGO_EXPECT_ROOT", filepath.Join(dir, "margo", "layerfs"))
	ctx := t.Context()
	cfg := Config{Command: exe}
	c, err := New(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.IsRemote() {
		t.Fatal("expected local client not to be remote")
	}
	if err := c.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.InitProject(ctx, "margo/test"); err != nil {
		t.Fatal(err)
	}
	var result struct{ ID int }
	if err := c.Call(ctx, []byte(`{"id":7}`), &result, "file", "apply"); err != nil || result.ID != 7 {
		t.Fatalf("apply: %v, %v", result, err)
	}
	var refusal *Error
	err = c.Call(ctx, nil, nil, "busy")
	if !IsCode(err, "Busy") || !errors.As(err, &refusal) || refusal.Fix != "retry" || !json.Valid(refusal.Detail) {
		t.Fatalf("refusal: %#v", err)
	}
	for _, arg := range []string{"bad", "oversize"} {
		if err := c.Call(ctx, nil, nil, arg); !IsCode(err, "Failed") {
			t.Fatalf("%s: %v", arg, err)
		}
	}
	short, err := New(Config{Command: exe, CallTimeout: "50ms"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := short.Call(ctx, nil, nil, "wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	t.Setenv("MARGO_EXTERNAL", "1")
	t.Setenv("MARGO_EXPECT_ROOT", cache)
	external, err := New(cfg, cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := external.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARGO_STUB_VERSION", "1.0.0")
	again, err := New(cfg, cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Probe(ctx); err != nil {
		t.Fatalf("cached probe: %v", err)
	}
	other := t.TempDir()
	t.Setenv("MARGO_EXPECT_ROOT", other)
	old, err := New(cfg, other)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Probe(ctx); !IsCode(err, "Unsupported") {
		t.Fatal(err)
	}
}

func TestClientWSLRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows bridge")
	}
	if _, err := New(Config{}, "/home/test/../../mnt/h/cache"); err == nil {
		t.Fatal("accepted mounted root")
	}
	if _, err := New(Config{Root: "/mnt/c/cache"}, ""); err == nil {
		t.Fatal("accepted mounted cfg.Root")
	}
	c, err := New(Config{WSLDistro: "Ubuntu"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsRemote() {
		t.Fatal("expected WSL client to be remote")
	}
	if c.Root() != "wsl:Ubuntu:$HOME/.cache/margo/layerfs" {
		t.Fatal(c.Root())
	}
	custom, err := New(Config{WSLDistro: "Ubuntu", Root: "/home/dev/../dev/.cache/layerfs/"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if custom.Root() != "wsl:Ubuntu:/home/dev/.cache/layerfs" {
		t.Fatalf("unexpected WSL cfg.Root: %q", custom.Root())
	}
}

func TestClientArgsAndRemoteRoot(t *testing.T) {
	if _, err := New(Config{Args: []string{"exec", "-i", "c", "layerfs"}}, ""); err == nil {
		t.Fatal("expected error when args are set without command")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	t.Setenv("MARGO_LAYERFS_CLIENT_STUB", "1")
	t.Setenv("MARGO_STUB_VERSION", "2.1.0")
	t.Setenv("MARGO_EXTERNAL", "")

	// Ensure ambient LAYERFS_ROOT is unset so we prove host UserCacheDir is not forced.
	origRoot, hadRoot := os.LookupEnv("LAYERFS_ROOT")
	if err := os.Unsetenv("LAYERFS_ROOT"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadRoot {
			_ = os.Setenv("LAYERFS_ROOT", origRoot)
		} else {
			_ = os.Unsetenv("LAYERFS_ROOT")
		}
	})

	args := []string{"exec", "-i", "margo-layerfs", "layerfs"}
	cfg := Config{Command: exe, Args: args}
	c, err := New(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	// Mutating caller's slice must not affect client.
	args[2] = "mutated"

	if !c.IsRemote() {
		t.Fatal("expected command+args client to be remote")
	}
	wantID := "exec:" + exe + ":exec -i margo-layerfs layerfs"
	if c.Root() != wantID {
		t.Fatalf("Root() = %q, want %q", c.Root(), wantID)
	}
	if filepath.IsAbs(c.Root()) {
		t.Fatalf("expected non-abs remote root identifier, got %q", c.Root())
	}

	t.Setenv("MARGO_EXPECT_PREFIX", "exec -i margo-layerfs layerfs")
	t.Setenv("MARGO_EXPECT_ROOT_UNSET", "1")
	if err := c.Probe(ctx); err != nil {
		t.Fatalf("probe with empty root: %v", err)
	}
	if err := c.Call(ctx, nil, nil, "missing127"); !IsCode(err, "Unavailable") {
		t.Fatalf("exit 127 should map to Unavailable, got %#v", err)
	}

	// Remote command with POSIX cfg.Root must clean POSIX path without Windows drive mangling.
	t.Setenv("MARGO_EXPECT_ROOT_UNSET", "")
	t.Setenv("MARGO_EXPECT_ROOT", "/var/lib/layerfs")
	withRoot, err := New(Config{
		Command: exe,
		Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
		Root:    "/var/lib/../lib/layerfs/",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !withRoot.IsRemote() {
		t.Fatal("expected remote client with POSIX root to be remote")
	}
	wantWithRoot := wantID + ":/var/lib/layerfs"
	if withRoot.Root() != wantWithRoot {
		t.Fatalf("Root() = %q, want %q", withRoot.Root(), wantWithRoot)
	}
	if err := withRoot.Probe(ctx); err != nil {
		t.Fatalf("probe with POSIX root: %v", err)
	}

	// OpenExisting with explicit POSIX root must override cfg.Root and use home get.
	t.Setenv("MARGO_EXTERNAL", "1")
	t.Setenv("MARGO_EXPECT_ROOT", "/srv/layerfs")
	ext, err := OpenExisting(Config{
		Command: exe,
		Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
		Root:    "/var/lib/layerfs",
	}, "/srv/./layerfs/")
	if err != nil {
		t.Fatal(err)
	}
	if ext.Root() != wantID+":/srv/layerfs" {
		t.Fatalf("OpenExisting Root() = %q", ext.Root())
	}
	if err := ext.Probe(ctx); err != nil {
		t.Fatalf("OpenExisting probe: %v", err)
	}

	// Probe cache must distinguish different Args prefixes.
	t.Setenv("MARGO_EXPECT_PREFIX", "exec -i other-container layerfs")
	t.Setenv("MARGO_STUB_VERSION", "1.0.0")
	otherArgs, err := OpenExisting(Config{
		Command: exe,
		Args:    []string{"exec", "-i", "other-container", "layerfs"},
	}, "/srv/layerfs")
	if err != nil {
		t.Fatal(err)
	}
	if err := otherArgs.Probe(ctx); !IsCode(err, "Unsupported") {
		t.Fatalf("expected distinct probe entry for different args, got %v", err)
	}
}

func TestClientWindowsPOSIXRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows POSIX root handling")
	}
	c, err := New(Config{Command: "layerfs-wrapper.cmd", Root: "/data/../var/layerfs/"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsRemote() {
		t.Fatal("expected POSIX root on Windows to be treated as remote")
	}
	if c.Root() != "/var/layerfs" {
		t.Fatalf("Root() = %q, want /var/layerfs (must not mangle with drive letter)", c.Root())
	}
	if filepath.IsAbs(c.Root()) {
		t.Fatalf("expected POSIX root on Windows not to be filepath.IsAbs: %q", c.Root())
	}
}

type stubCaller struct{}

func (stubCaller) Call(context.Context, []byte, any, ...string) error { return nil }

func TestSnapshotCloneIsolated(t *testing.T) {
	var nilSnap *Snapshot
	if nilSnap.CloneIsolated() != nil {
		t.Fatal("nil CloneIsolated should return nil")
	}
	if nilSnap.Err() != nil {
		t.Fatal("nil Err should return nil")
	}
	nilSnap.Bind(nil)()
	nilSnap.Fail(errors.New("ignored"))

	origCtx, origCancel := context.WithCancelCause(t.Context())
	defer origCancel(nil)

	orig := &Snapshot{
		Client:  stubCaller{},
		Project: "margo/repo_1",
		Base:    "c_base",
		Head:    "c_head",
		GitDir:  "/repo",
		BaseSHA: "aaaa",
		HeadSHA: "bbbb",
		Root:    "exec:docker:exec -i c layerfs",
		Backend: "layerfs-strict",
	}
	unbindOrig := orig.Bind(origCancel)
	defer unbindOrig()

	errOrig := errors.New("orig failed")
	orig.Fail(errOrig)
	if !errors.Is(orig.Err(), errOrig) || !errors.Is(context.Cause(origCtx), errOrig) {
		t.Fatalf("orig fail state: err=%v cause=%v", orig.Err(), context.Cause(origCtx))
	}

	clone := orig.CloneIsolated()
	if clone == orig {
		t.Fatal("CloneIsolated must return a distinct Snapshot")
	}
	if clone.Err() != nil {
		t.Fatalf("clone must start with nil Err, got %v", clone.Err())
	}
	if clone.Client != orig.Client || clone.Project != orig.Project ||
		clone.Base != orig.Base || clone.Head != orig.Head ||
		clone.GitDir != orig.GitDir || clone.BaseSHA != orig.BaseSHA ||
		clone.HeadSHA != orig.HeadSHA || clone.Root != orig.Root ||
		clone.Backend != orig.Backend {
		t.Fatalf("clone metadata mismatch: %#v vs %#v", clone, orig)
	}

	// Failing a fresh clone must not affect another clone or the original.
	cloneCtx, cloneCancel := context.WithCancelCause(t.Context())
	defer cloneCancel(nil)
	unbindClone := clone.Bind(cloneCancel)
	defer unbindClone()

	other := clone.CloneIsolated()
	errClone := errors.New("clone failed")
	clone.Fail(errClone)
	if !errors.Is(clone.Err(), errClone) || !errors.Is(context.Cause(cloneCtx), errClone) {
		t.Fatalf("clone fail state: err=%v cause=%v", clone.Err(), context.Cause(cloneCtx))
	}
	if !errors.Is(orig.Err(), errOrig) {
		t.Fatalf("orig Err mutated: %v", orig.Err())
	}
	if other.Err() != nil {
		t.Fatalf("sibling clone Err mutated: %v", other.Err())
	}
}
