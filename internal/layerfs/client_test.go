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
	if args[len(args)-1] != "--json" || os.Getenv("LAYERFS_CALLER") != "margo" || os.Getenv("LAYERFS_ROOT") != os.Getenv("MARGO_EXPECT_ROOT") {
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
	c, err := New(Config{WSLDistro: "Ubuntu"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Root() != "wsl:Ubuntu:$HOME/.cache/margo/layerfs" {
		t.Fatal(c.Root())
	}
}
