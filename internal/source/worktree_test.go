package source

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/store"
)

func recordGitRuns(t *testing.T) func() [][]string {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	orig := gitRun
	gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		mu.Lock()
		calls = append(calls, slices.Clone(args))
		mu.Unlock()
		return orig(ctx, dir, args...)
	}
	t.Cleanup(func() { gitRun = orig })
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		out := make([][]string, len(calls))
		for i, c := range calls {
			out[i] = slices.Clone(c)
		}
		return out
	}
}

func hasWorktreeSubcommandWithLongpaths(calls [][]string, subcmd string) bool {
	for _, args := range calls {
		if len(args) >= 4 && args[0] == "-c" && args[1] == "core.longpaths=true" && args[2] == "worktree" && args[3] == subcmd {
			return true
		}
	}
	return false
}

func TestAddWorktreePassesLongpathsAndUsesCompactDirName(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	headSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	recorded := recordGitRuns(t)
	wt1, cleanup1, err := addWorktree(context.Background(), dir, headSHA)
	if err != nil {
		t.Fatalf("addWorktree 1: %v", err)
	}
	wt2, cleanup2, err := addWorktree(context.Background(), dir, headSHA)
	if err != nil {
		cleanup1()
		t.Fatalf("addWorktree 2: %v", err)
	}
	t.Cleanup(cleanup2)
	t.Cleanup(cleanup1)

	if wt1 == wt2 {
		t.Fatalf("consecutive worktrees collided: %q", wt1)
	}
	for _, wt := range []string{wt1, wt2} {
		base := filepath.Base(wt)
		if len(base) > 20 {
			t.Errorf("worktree dir name %q too long (%d chars, want <= 20)", base, len(base))
		}
		if strings.HasPrefix(base, headSHA[:12]+"-") {
			t.Errorf("worktree dir name %q should not use legacy long head-unixnano prefix", base)
		}
		pid, ok := parseWorktreePID(base)
		if !ok || pid != os.Getpid() {
			t.Errorf("parseWorktreePID(%q) = (%d, %v), want (%d, true)", base, pid, ok, os.Getpid())
		}
	}

	cleanup1()
	cleanup2()

	calls := recorded()
	if !hasWorktreeSubcommandWithLongpaths(calls, "add") {
		t.Fatalf("expected git -c core.longpaths=true worktree add, got calls: %v", calls)
	}
	if !hasWorktreeSubcommandWithLongpaths(calls, "remove") {
		t.Fatalf("expected git -c core.longpaths=true worktree remove, got calls: %v", calls)
	}
}

func TestGeneratedAttrsViaWorktreePassesLongpathsAndCompactDirName(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, ".gitattributes", "gen.go linguist-generated=true\n")
	writeFile(t, dir, "gen.go", "package p\n")
	writeFile(t, dir, "hand.go", "package p\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	headSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	recorded := recordGitRuns(t)
	generated, _, err := generatedAttrsViaWorktree(context.Background(), dir, headSHA, []*diff.File{
		{Path: "gen.go"},
		{Path: "hand.go"},
	})
	if err != nil {
		t.Fatalf("generatedAttrsViaWorktree: %v", err)
	}
	if !generated["gen.go"] || generated["hand.go"] {
		t.Fatalf("unexpected generated attrs: %v", generated)
	}

	calls := recorded()
	if !hasWorktreeSubcommandWithLongpaths(calls, "add") {
		t.Fatalf("expected git -c core.longpaths=true worktree add in generatedAttrsViaWorktree, got calls: %v", calls)
	}
	for _, args := range calls {
		if len(args) >= 6 && args[0] == "-c" && args[1] == "core.longpaths=true" && args[2] == "worktree" && args[3] == "add" {
			base := filepath.Base(args[5])
			if len(base) > 20 {
				t.Fatalf("generatedAttrsViaWorktree dir name %q too long (%d chars)", base, len(base))
			}
			if pid, ok := parseWorktreePID(base); !ok || pid != os.Getpid() {
				t.Fatalf("parseWorktreePID(%q) = (%d, %v), want (%d, true)", base, pid, ok, os.Getpid())
			}
		}
	}
}

func TestParseWorktreePIDCompactAndCleanStaleWorktrees(t *testing.T) {
	for _, pid := range []int{1, 40, 4242, 65535, 4194304} {
		name := formatWorktreeDirName(pid, 17, "9f3a2b")
		if len(name) > 20 {
			t.Errorf("formatWorktreeDirName(%d) = %q too long (%d chars)", pid, name, len(name))
		}
		got, ok := parseWorktreePID(name)
		if !ok || got != pid {
			t.Errorf("parseWorktreePID(%q) = (%d, %v), want (%d, true)", name, got, ok, pid)
		}
	}
	for _, bad := range []string{"w-1-a1b2c3", "w0-1-a1b2c3", "w39u-0-a1b2c3", "w39u-1-zzzzzz", "w39u-1-ab", "w39u-1-ABCDEF"} {
		if pid, ok := parseWorktreePID(bad); ok {
			t.Errorf("parseWorktreePID(%q) = (%d, true), want false", bad, pid)
		}
	}

	dir := t.TempDir()
	now := time.Now()
	mkEntry := func(name string, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		return p
	}

	deadOld := mkEntry(formatWorktreeDirName(1001, 1, "a1b2c3"), 10*time.Minute)
	deadFresh := mkEntry(formatWorktreeDirName(1001, 2, "d4e5f6"), 2*time.Minute)
	aliveOld := mkEntry(formatWorktreeDirName(2002, 3, "012345"), 25*time.Hour)

	cleanStaleWorktreesAt(dir, now, 24*time.Hour, 5*time.Minute, func(pid int) bool {
		return pid == 2002
	})

	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	if exists(deadOld) {
		t.Fatal("dead compact PID worktree older than 5m should be pruned")
	}
	if !exists(deadFresh) {
		t.Fatal("dead compact PID worktree younger than 5m should be preserved")
	}
	if !exists(aliveOld) {
		t.Fatal("alive compact PID worktree should be preserved")
	}
}

func TestCommittedExclusionsUsesGeneratedAttrsFallbackForGitTree(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, ".gitattributes", "gen.go linguist-generated=true\n")
	writeFile(t, dir, "gen.go", "package p\nvar G = 1\n")
	writeFile(t, dir, "hand.go", "package p\nvar H = 1\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "gen.go", "package p\nvar G = 2\n")
	writeFile(t, dir, "hand.go", "package p\nvar H = 2\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")

	orig := gitRun
	var sawUnsupportedSource bool
	gitRun = func(ctx context.Context, d string, args ...string) (string, error) {
		if len(args) >= 3 && args[0] == "check-attr" && slices.Contains(args, "--source") {
			sawUnsupportedSource = true
			return "", errors.New("git check-attr: error: unknown option `source'")
		}
		return orig(ctx, d, args...)
	}
	t.Cleanup(func() { gitRun = orig })

	input, cleanup, err := Prepare(context.Background(), Options{
		RepoDir:   dir,
		Base:      baseSHA,
		Head:      "HEAD",
		FSBackend: "git-tree",
	})
	if err != nil {
		t.Fatalf("Prepare(git-tree): %v", err)
	}
	defer cleanup()

	if !sawUnsupportedSource {
		t.Fatal("expected check-attr --source to be attempted")
	}
	if input.FS == nil || input.FS.Name() != "git-tree" {
		t.Fatalf("expected git-tree backend to be preserved, got %v", input.FS)
	}
	if reviewed := input.Diff.Reviewed(); len(reviewed) != 1 || reviewed[0].Path != "hand.go" {
		t.Fatalf("reviewed = %+v, want only hand.go", reviewed)
	}
	if excluded := input.Diff.Excluded(); len(excluded) != 1 || excluded[0].Path != "gen.go" || excluded[0].ExcludedReason != diff.ExclusionGenerated {
		t.Fatalf("excluded = %+v, want gen.go generated", excluded)
	}
}
