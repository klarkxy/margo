//go:build windows

package gitx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

var testGetConsoleWindow = syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow")

func countCoreLongpaths(args []string) int {
	n := 0
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" && i+1 < len(args) && isCoreLongpathsConfig(args[i+1]) {
			n++
			i++
		}
	}
	return n
}

func TestCommandSetsLongpathsOnWindowsUnlessProvided(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()

	cmd, err := Command(context.Background(), t.TempDir(), "status")
	if err != nil {
		t.Fatal(err)
	}
	if got := countCoreLongpaths(cmd.Args); got != 1 || !slices.Contains(cmd.Args, "core.longpaths=true") {
		t.Fatalf("expected single -c core.longpaths=true in %v, count=%d", cmd.Args, got)
	}

	cmdExplicit, err := Command(context.Background(), t.TempDir(), "-c", "core.longpaths=true", "worktree", "add")
	if err != nil {
		t.Fatal(err)
	}
	if got := countCoreLongpaths(cmdExplicit.Args); got != 1 {
		t.Fatalf("expected no duplicate core.longpaths in %v, count=%d", cmdExplicit.Args, got)
	}

	cmdFalse, err := Command(context.Background(), t.TempDir(), "-c", "core.longpaths=false", "status")
	if err != nil {
		t.Fatal(err)
	}
	if got := countCoreLongpaths(cmdFalse.Args); got != 1 || slices.Contains(cmdFalse.Args, "core.longpaths=true") {
		t.Fatalf("expected caller core.longpaths=false to be preserved in %v", cmdFalse.Args)
	}
}

func TestCommandHidesWindow(t *testing.T) {
	restore := store.SetCacheDirForTest(t.TempDir())
	defer restore()
	cmd, err := Command(context.Background(), t.TempDir(), "status")
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ := testGetConsoleWindow.Call()
	if h != 0 {
		if cmd.SysProcAttr != nil {
			t.Fatalf("SysProcAttr was modified although this process owns a console: %#v", cmd.SysProcAttr)
		}
		return
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&0x08000000 == 0 {
		t.Fatalf("CREATE_NO_WINDOW missing from git command in a console-less process: %#v", cmd.SysProcAttr)
	}
}

func TestIsCachedCloneDirWindowsCaseInsensitive(t *testing.T) {
	cache := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cache, "repos", "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	upperCache := strings.ToUpper(cache)
	lowerClone := filepath.Join(strings.ToLower(cache), "repos", "acme", "app")
	if !isCachedCloneDir(upperCache, lowerClone) {
		t.Fatalf("isCachedCloneDir(%q, %q) = false, want true", upperCache, lowerClone)
	}
	if env := credentialEnv(context.Background(), upperCache, lowerClone, false); len(env) == 0 {
		t.Fatal("credentialEnv returned nil for case-differing cached clone dir")
	}
}
