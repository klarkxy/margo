package layerfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Re-exec the test binary as a standalone CLI, including on Windows.
func init() {
	if reply := os.Getenv("MARGO_LAYERFS_STUB_REPLY"); reply != "" {
		fmt.Print(reply)
		os.Exit(0)
	}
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
		_, _ = io.Copy(os.Stdout, os.Stdin)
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

func interceptExec(t *testing.T, reply string) *struct {
	calls int
	name  string
	args  []string
} {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARGO_LAYERFS_STUB_REPLY", reply)
	rec := &struct {
		calls int
		name  string
		args  []string
	}{}
	orig := execCommandContext
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		rec.calls++
		rec.name = name
		rec.args = slices.Clone(arg)
		return orig(ctx, exe)
	}
	t.Cleanup(func() { execCommandContext = orig })
	return rec
}

func TestClientContainerExecCallEnvForwarding(t *testing.T) {
	cases := []struct {
		name     string
		cfg      Config
		callArgs []string
		wantArgs []string
	}{
		{
			name: "docker exec injects caller and root after exec",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"-i", "margo-layerfs", "layerfs", "--version", "--json",
			},
		},
		{
			name: "docker.exe with empty root omits LAYERFS_ROOT",
			cfg: Config{
				Command: `C:\Program Files\Docker\docker.exe`,
				Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
			},
			callArgs: []string{"home", "get"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-i", "margo-layerfs", "layerfs", "home", "get", "--json",
			},
		},
		{
			name: "podman exec respects explicit -e LAYERFS_ROOT",
			cfg: Config{
				Command: "/usr/bin/podman",
				Args:    []string{"exec", "-i", "-e", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-i", "-e", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs", "--version", "--json",
			},
		},
		{
			name: "docker exec respects --env=LAYERFS_ROOT and clustered -e",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "--env=LAYERFS_ROOT=/custom", "-eLAYERFS_CALLER=custom", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-i", "--env=LAYERFS_ROOT=/custom", "-eLAYERFS_CALLER=custom",
				"margo-layerfs", "layerfs", "--version", "--json",
			},
		},
		{
			name: "docker exec respects clustered -ie LAYERFS_ROOT",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-ie", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-ie", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs", "--version", "--json",
			},
		},
		{
			name: "docker exec respects --env LAYERFS_ROOT without duplicating",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "--env", "LAYERFS_ROOT", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-i", "--env", "LAYERFS_ROOT", "margo-layerfs", "layerfs", "--version", "--json",
			},
		},
		{
			name: "podman exec value-taking flags do not mask subsequent -e",
			cfg: Config{
				Command: "podman",
				Args: []string{
					"exec", "--cap-add", "SYS_PTRACE", "--cap-drop", "NET_RAW",
					"--cidfile", "/run/ctr.cid", "--preserve-fd", "3", "--preserve-fds", "2",
					"-i", "-e", "LAYERFS_ROOT=/custom", "ctr", "layerfs",
				},
				Root: "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"--cap-add", "SYS_PTRACE", "--cap-drop", "NET_RAW",
				"--cidfile", "/run/ctr.cid", "--preserve-fd", "3", "--preserve-fds", "2",
				"-i", "-e", "LAYERFS_ROOT=/custom", "ctr", "layerfs", "--version", "--json",
			},
		},
		{
			name: "podman exec respects --env-merge space and equals forms",
			cfg: Config{
				Command: "podman",
				Args: []string{
					"exec", "-i", "--env-merge", "LAYERFS_ROOT=/merged", "--env-merge=LAYERFS_CALLER=custom",
					"ctr", "layerfs",
				},
				Root: "/data/layerfs",
			},
			callArgs: []string{"--version"},
			wantArgs: []string{
				"exec", "-i", "--env-merge", "LAYERFS_ROOT=/merged", "--env-merge=LAYERFS_CALLER=custom",
				"ctr", "layerfs", "--version", "--json",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := interceptExec(t, `{"version":"2.0.0"}`)
			c, err := New(tc.cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), nil, nil, tc.callArgs...); err != nil {
				t.Fatalf("Call failed: %v", err)
			}
			if rec.calls != 1 || rec.name != tc.cfg.Command {
				t.Fatalf("exec called %d times with %q, want 1 time with %q", rec.calls, rec.name, tc.cfg.Command)
			}
			if !slices.Equal(rec.args, tc.wantArgs) {
				t.Fatalf("argv =\n  %q\nwant:\n  %q", rec.args, tc.wantArgs)
			}
		})
	}
}

func TestParseContainerExecEnvMergeAndInteractive(t *testing.T) {
	t.Run("env-merge space and equals forms locate container and record env vars", func(t *testing.T) {
		idx, envVars, interactive, ok := parseContainerExec([]string{
			"exec", "--env-merge", "LAYERFS_ROOT=/pod/root", "--env-merge=FOO=bar", "ctr", "layerfs",
		})
		if !ok || idx != 4 || interactive {
			t.Fatalf("parseContainerExec = (idx=%d, interactive=%v, ok=%v), want (4, false, true)", idx, interactive, ok)
		}
		if !envVars["LAYERFS_ROOT"] || !envVars["FOO"] || envVars["LAYERFS_CALLER"] {
			t.Fatalf("unexpected envVars: %v", envVars)
		}
	})

	t.Run("env-merge missing value fails closed", func(t *testing.T) {
		if _, _, _, ok := parseContainerExec([]string{"exec", "--env-merge"}); ok {
			t.Fatal("expected parse failure for trailing --env-merge without value")
		}
	})

	t.Run("podman InitProject with --env-merge locates container cleanly", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "podman",
			Args:    []string{"exec", "-i", "--env-merge", "LAYERFS_ROOT=/pod/root", "--env-merge=OTHER=1", "ctr", "layerfs"},
			Root:    "/data/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.InitProject(t.Context(), "margo/repo_merge"); err != nil {
			t.Fatalf("InitProject failed: %v", err)
		}
		wantArgs := []string{
			"exec", "-e", "LAYERFS_CALLER=margo",
			"-i", "--env-merge", "LAYERFS_ROOT=/pod/root", "--env-merge=OTHER=1", "ctr",
			"/bin/sh", "-c", remoteInitScript, "margo",
			"layerfs", "project", "init", "margo/repo_merge",
		}
		if !slices.Equal(rec.args, wantArgs) {
			t.Fatalf("argv =\n  %q\nwant:\n  %q", rec.args, wantArgs)
		}
	})
}

func TestClientContainerExecCallAutoInjectInteractive(t *testing.T) {
	payload := []byte(`[{"op":"write","path":"/a.go","content":"package p\n"}]`)
	cases := []struct {
		name     string
		cfg      Config
		stdin    []byte
		wantArgs []string
	}{
		{
			name: "docker exec without -i injects -i when stdin is non-empty",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-i", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"margo-layerfs", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "podman exec without -i injects -i when stdin is non-empty",
			cfg: Config{
				Command: "podman",
				Args:    []string{"exec", "-u", "1000", "ctr", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-i", "-e", "LAYERFS_CALLER=margo",
				"-u", "1000", "ctr", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec without -i does not inject -i when stdin is empty",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "margo-layerfs", "layerfs"},
			},
			stdin: nil,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"margo-layerfs", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec with -i does not duplicate -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-i", "margo-layerfs", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec with clustered -ti does not duplicate -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-ti", "margo-layerfs", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-ti", "margo-layerfs", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec with clustered -ie does not duplicate -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-ie", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-ie", "LAYERFS_ROOT=/custom", "margo-layerfs", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "podman exec with --interactive does not duplicate -i",
			cfg: Config{
				Command: "podman",
				Args:    []string{"exec", "--interactive", "ctr", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"--interactive", "ctr", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec with --interactive=true does not duplicate -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "--interactive=true", "ctr", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"--interactive=true", "ctr", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec with -ei treats i as env var name and still injects -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-ei", "ctr", "layerfs"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-i", "-e", "LAYERFS_CALLER=margo",
				"-ei", "ctr", "layerfs", "file", "apply", "--json",
			},
		},
		{
			name: "docker exec ignores -i appearing after container name and still injects -i",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "ctr", "layerfs", "-i"},
			},
			stdin: payload,
			wantArgs: []string{
				"exec", "-i", "-e", "LAYERFS_CALLER=margo",
				"ctr", "layerfs", "-i", "file", "apply", "--json",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := interceptExec(t, `{}`)
			c, err := New(tc.cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), tc.stdin, nil, "file", "apply"); err != nil {
				t.Fatalf("Call failed: %v", err)
			}
			if rec.calls != 1 {
				t.Fatalf("expected 1 exec call, got %d", rec.calls)
			}
			if !slices.Equal(rec.args, tc.wantArgs) {
				t.Fatalf("argv =\n  %q\nwant:\n  %q", rec.args, tc.wantArgs)
			}
		})
	}
}

func TestClientContainerExecInitProject(t *testing.T) {
	if strings.Contains(remoteInitScript, "exec ") {
		t.Fatalf("remoteInitScript must not use exec before command or EXIT trap will not run: %q", remoteInitScript)
	}
	if !strings.Contains(remoteInitScript, "mktemp -d /tmp/margo-layerfs.XXXXXXXX") ||
		!strings.Contains(remoteInitScript, `trap 'rmdir -- "$empty"' EXIT`) ||
		!strings.Contains(remoteInitScript, `"$@" "$empty" --json`) {
		t.Fatalf("unexpected remoteInitScript: %q", remoteInitScript)
	}

	cases := []struct {
		name     string
		cfg      Config
		project  string
		wantArgs []string
	}{
		{
			name: "basic docker exec",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "margo-layerfs", "layerfs"},
				Root:    "/data/layerfs",
			},
			project: "margo/repo_1",
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"-i", "margo-layerfs",
				"/bin/sh", "-c", remoteInitScript, "margo",
				"layerfs", "project", "init", "margo/repo_1",
			},
		},
		{
			name: "docker exec with user and workdir flags and absolute binary",
			cfg: Config{
				Command: "docker",
				Args:    []string{"exec", "-i", "-u", "1000", "-w", "/work", "margo-layerfs", "/usr/local/bin/layerfs"},
				Root:    "/data/layerfs",
			},
			project: "margo/repo_2",
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"-i", "-u", "1000", "-w", "/work", "margo-layerfs",
				"/bin/sh", "-c", remoteInitScript, "margo",
				"/usr/local/bin/layerfs", "project", "init", "margo/repo_2",
			},
		},
		{
			name: "podman.exe with combined flags long flags env override and double dash",
			cfg: Config{
				Command: "podman.exe",
				Args: []string{
					"exec", "-it", "--user=1000:1000", "--workdir", "/work",
					"--privileged", "--env=LAYERFS_ROOT=/pod/root", "--env-file", "/tmp/env",
					"--detach-keys", "ctrl-p,ctrl-q", "--", "margo-layerfs", "env", "EXTRA=1", "layerfs",
				},
				Root: "/data/layerfs",
			},
			project: "margo/repo_3",
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo",
				"-it", "--user=1000:1000", "--workdir", "/work",
				"--privileged", "--env=LAYERFS_ROOT=/pod/root", "--env-file", "/tmp/env",
				"--detach-keys", "ctrl-p,ctrl-q", "--", "margo-layerfs",
				"/bin/sh", "-c", remoteInitScript, "margo",
				"env", "EXTRA=1", "layerfs", "project", "init", "margo/repo_3",
			},
		},
		{
			name: "podman exec --cap-add and value-taking flags locate container cleanly",
			cfg: Config{
				Command: "podman",
				Args: []string{
					"exec", "--cap-add", "SYS_PTRACE", "-i", "ctr", "layerfs",
				},
				Root: "/data/layerfs",
			},
			project: "margo/repo_4",
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"--cap-add", "SYS_PTRACE", "-i", "ctr",
				"/bin/sh", "-c", remoteInitScript, "margo",
				"layerfs", "project", "init", "margo/repo_4",
			},
		},
		{
			name: "podman exec with cap-drop cidfile preserve-fd and preserve-fds",
			cfg: Config{
				Command: "podman",
				Args: []string{
					"exec", "--cap-add", "SYS_PTRACE", "--cap-drop", "NET_RAW",
					"--cidfile", "/run/ctr.cid", "--preserve-fd", "3", "--preserve-fds", "2",
					"-i", "ctr", "layerfs",
				},
				Root: "/data/layerfs",
			},
			project: "margo/repo_5",
			wantArgs: []string{
				"exec", "-e", "LAYERFS_CALLER=margo", "-e", "LAYERFS_ROOT=/data/layerfs",
				"--cap-add", "SYS_PTRACE", "--cap-drop", "NET_RAW",
				"--cidfile", "/run/ctr.cid", "--preserve-fd", "3", "--preserve-fds", "2",
				"-i", "ctr",
				"/bin/sh", "-c", remoteInitScript, "margo",
				"layerfs", "project", "init", "margo/repo_5",
			},
		},
	}

	hostTemp := os.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := interceptExec(t, "{}")
			c, err := New(tc.cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.InitProject(t.Context(), tc.project); err != nil {
				t.Fatalf("InitProject failed: %v", err)
			}
			if rec.calls != 1 {
				t.Fatalf("expected 1 exec call, got %d", rec.calls)
			}
			if !slices.Equal(rec.args, tc.wantArgs) {
				t.Fatalf("argv =\n  %q\nwant:\n  %q", rec.args, tc.wantArgs)
			}
			for _, a := range rec.args {
				if hostTemp != "" && hostTemp != "/tmp" && strings.Contains(a, hostTemp) {
					t.Fatalf("host temp dir %q leaked into remote arg %q", hostTemp, a)
				}
			}
		})
	}

	t.Run("missing inner command returns error without invoking host temp dir", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "docker",
			Args:    []string{"exec", "-i", "margo-layerfs"},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.InitProject(t.Context(), "margo/repo_1"); !IsCode(err, "Failed") {
			t.Fatalf("expected Failed error, got %v", err)
		}
		if rec.calls != 0 {
			t.Fatalf("expected 0 exec calls, got %d", rec.calls)
		}
	})
}

func TestClientSSHAndCustomRemoteInitProject(t *testing.T) {
	t.Run("ssh uses safe POSIX single-quoted remote sh with mktemp", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "ssh",
			Args:    []string{"-i", "/home/dev/.ssh/id_ed25519", "-p", "2222", "-o", "BatchMode=yes", "dev@host", "/usr/local/bin/layerfs"},
			Root:    "/srv/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		project := "margo/a'b$(id)"
		if err := c.InitProject(t.Context(), project); err != nil {
			t.Fatalf("InitProject failed: %v", err)
		}
		if rec.calls != 1 {
			t.Fatalf("expected 1 call, got %d", rec.calls)
		}
		wantPrefix := []string{"-i", "/home/dev/.ssh/id_ed25519", "-p", "2222", "-o", "BatchMode=yes", "dev@host"}
		if len(rec.args) != len(wantPrefix)+1 || !slices.Equal(rec.args[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("unexpected ssh prefix: %q", rec.args)
		}
		remote := rec.args[len(wantPrefix)]
		if !strings.HasPrefix(remote, "/bin/sh -c "+shQuote(remoteInitScript)+" margo ") {
			t.Fatalf("unexpected remote command: %q", remote)
		}
		for _, wantPart := range []string{
			"'env'",
			"'LAYERFS_CALLER=margo'",
			"'LAYERFS_ROOT=/srv/layerfs'",
			"'/usr/local/bin/layerfs'",
			"'project'",
			"'init'",
			`'margo/a'\''b$(id)'`,
		} {
			if !strings.Contains(remote, wantPart) {
				t.Fatalf("remote command missing %s: %q", wantPart, remote)
			}
		}
	})

	t.Run("ssh respects explicit leading LAYERFS_ROOT", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "ssh.exe",
			Args:    []string{"-qT", "dev@host", "LAYERFS_ROOT=/custom", "layerfs"},
			Root:    "/srv/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.InitProject(t.Context(), "margo/repo_1"); err != nil {
			t.Fatalf("InitProject failed: %v", err)
		}
		remote := rec.args[len(rec.args)-1]
		if strings.Contains(remote, "LAYERFS_ROOT=/srv/layerfs") || !strings.Contains(remote, "'LAYERFS_ROOT=/custom'") {
			t.Fatalf("unexpected LAYERFS_ROOT handling in ssh remote command: %q", remote)
		}
	})

	t.Run("unrecognized remote wrapper refuses host temp dir", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "kubectl",
			Args:    []string{"exec", "-i", "layerfs-pod", "--", "layerfs"},
			Root:    "/data/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.InitProject(t.Context(), "margo/repo_1"); !IsCode(err, "Unsupported") {
			t.Fatalf("expected Unsupported error, got %v", err)
		}
		if rec.calls != 0 {
			t.Fatalf("expected 0 exec calls, got %d", rec.calls)
		}
	})

	if runtime.GOOS == "windows" {
		t.Run("windows POSIX root wrapper refuses host temp dir", func(t *testing.T) {
			rec := interceptExec(t, "{}")
			c, err := New(Config{Command: "layerfs-wrapper.cmd", Root: "/var/layerfs"}, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.InitProject(t.Context(), "margo/repo_1"); !IsCode(err, "Unsupported") {
				t.Fatalf("expected Unsupported error, got %v", err)
			}
			if rec.calls != 0 {
				t.Fatalf("expected 0 exec calls, got %d", rec.calls)
			}
		})
	}
}

func TestClientSSHCallSafeQuotingAndEnvForwarding(t *testing.T) {
	t.Run("adversarial arguments are POSIX single-quoted and env vars are forwarded", func(t *testing.T) {
		rec := interceptExec(t, `{"ok":true}`)
		c, err := New(Config{
			Command: "ssh",
			Args:    []string{"-i", "/home/dev/.ssh/id_ed25519", "-p", "2222", "-o", "BatchMode=yes", "dev@host", "/usr/local/bin/layerfs"},
			Root:    "/data/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		adversarial := []string{
			"search",
			"margo/repo",
			"main",
			"; id",
			"$(whoami)",
			"`touch /tmp/pwn`",
			"a'b",
			"'a'b'",
			"$HOME",
			"| cat /etc/passwd",
		}
		if err := c.Call(t.Context(), nil, nil, adversarial...); err != nil {
			t.Fatalf("Call failed: %v", err)
		}
		if rec.calls != 1 {
			t.Fatalf("expected 1 exec call, got %d", rec.calls)
		}
		wantPrefix := []string{"-i", "/home/dev/.ssh/id_ed25519", "-p", "2222", "-o", "BatchMode=yes", "dev@host"}
		if len(rec.args) != len(wantPrefix)+1 || !slices.Equal(rec.args[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("ssh argv must pass prefix plus one single-quoted remote string, got %q", rec.args)
		}
		wantRemote := strings.Join([]string{
			`'env'`,
			`'LAYERFS_CALLER=margo'`,
			`'LAYERFS_ROOT=/data/layerfs'`,
			`'/usr/local/bin/layerfs'`,
			`'search'`,
			`'margo/repo'`,
			`'main'`,
			`'; id'`,
			`'$(whoami)'`,
			"'`touch /tmp/pwn`'",
			`'a'\''b'`,
			`''\''a'\''b'\'''`,
			`'$HOME'`,
			`'| cat /etc/passwd'`,
			`'--json'`,
		}, " ")
		if got := rec.args[len(wantPrefix)]; got != wantRemote {
			t.Fatalf("remote command =\n  %s\nwant:\n  %s", got, wantRemote)
		}
	})

	t.Run("ssh.exe respects explicit LAYERFS_ROOT without duplicating", func(t *testing.T) {
		cases := []struct {
			name       string
			args       []string
			root       string
			wantRemote string
		}{
			{
				name: "leading assignment",
				args: []string{"-qT", "dev@host", "LAYERFS_ROOT=/custom", "layerfs"},
				root: "/data/layerfs",
				wantRemote: strings.Join([]string{
					`'env'`, `'LAYERFS_CALLER=margo'`, `'LAYERFS_ROOT=/custom'`, `'layerfs'`, `'--version'`, `'--json'`,
				}, " "),
			},
			{
				name: "leading env assignment",
				args: []string{"dev@host", "env", "LAYERFS_ROOT=/custom", "LAYERFS_CALLER=custom", "layerfs"},
				root: "/data/layerfs",
				wantRemote: strings.Join([]string{
					`'env'`, `'env'`, `'LAYERFS_ROOT=/custom'`, `'LAYERFS_CALLER=custom'`, `'layerfs'`, `'--version'`, `'--json'`,
				}, " "),
			},
			{
				name: "empty root omits LAYERFS_ROOT",
				args: []string{"dev@host", "layerfs"},
				root: "",
				wantRemote: strings.Join([]string{
					`'env'`, `'LAYERFS_CALLER=margo'`, `'layerfs'`, `'--version'`, `'--json'`,
				}, " "),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := interceptExec(t, `{"version":"2.0.0"}`)
				c, err := New(Config{
					Command: `C:\Windows\System32\OpenSSH\ssh.exe`,
					Args:    tc.args,
					Root:    tc.root,
				}, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Call(t.Context(), nil, nil, "--version"); err != nil {
					t.Fatalf("Call failed: %v", err)
				}
				if rec.calls != 1 {
					t.Fatalf("expected 1 exec call, got %d", rec.calls)
				}
				if got := rec.args[len(rec.args)-1]; got != tc.wantRemote {
					t.Fatalf("remote command =\n  %s\nwant:\n  %s", got, tc.wantRemote)
				}
			})
		}
	})

	t.Run("ssh missing remote command fails closed without invoking exec", func(t *testing.T) {
		rec := interceptExec(t, "{}")
		c, err := New(Config{
			Command: "ssh",
			Args:    []string{"-i", "/home/dev/.ssh/id_ed25519", "dev@host"},
			Root:    "/data/layerfs",
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Call(t.Context(), nil, nil, "--version"); !IsCode(err, "Failed") {
			t.Fatalf("expected Failed error, got %v", err)
		}
		if rec.calls != 0 {
			t.Fatalf("expected 0 exec calls, got %d", rec.calls)
		}
	})
}
