package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "margo@example.invalid")
	runGit(t, dir, "config", "user.name", "Margo")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func writeFile(t *testing.T, dir, path, text string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareWorktreeIncludesTrackedAndUntrackedChanges(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "README.md", "base purpose")
	writeFile(t, dir, "README.txt", "fallback")
	writeFile(t, dir, "AGENTS.md", "base rules\n")
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, "README.md", "changed purpose")
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	writeFile(t, dir, "new.txt", "new\n")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Readme != "base purpose" {
		t.Fatalf("expected base README, got %q", input.Readme)
	}
	if input.Mode != ModeWorktree || input.RepoDir != dir || input.MainDir != dir {
		t.Fatalf("bad worktree input: %#v", input)
	}
	paths := map[string]bool{}
	for _, f := range input.Diff.Reviewed() {
		paths[f.Path] = true
	}
	if !paths["a.txt"] || !paths["new.txt"] {
		t.Fatalf("missing tracked or untracked change: %#v", paths)
	}
	if len(input.Rules) != 1 || input.Rules[0].Path != "AGENTS.md" {
		t.Fatalf("rules not loaded from base: %#v", input.Rules)
	}
}

func TestPrepareWorktreePreservesPatchPathsAndAnchors(t *testing.T) {
	dir := initRepo(t)
	runGit(t, dir, "config", "diff.srcPrefix", "b/")
	runGit(t, dir, "config", "diff.dstPrefix", "a/")
	const path = "with space.md"
	contextLines := strings.Repeat("unchanged\n", 12)
	writeFile(t, dir, path, "before\n-- old\nold second\n"+contextLines+"last old")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, path, "before\n++ literal\nnew second\n"+contextLines+"last new")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	files := input.Diff.Reviewed()
	if len(files) != 1 {
		t.Fatalf("got %d reviewed files, want 1", len(files))
	}
	f := files[0]
	if f.Path != path || f.Added != 3 || f.Deleted != 3 || len(f.Hunks) != 2 {
		t.Fatalf("unexpected parsed file: %#v", f)
	}
	numbered := numberedDiffFile(f)
	for _, want := range []string{
		"      - -- old  [base 2]\n      - old second  [base 3]\n",
		"    2 + ++ literal\n    3 + new second\n",
		"   16 + last new\n",
	} {
		if !strings.Contains(numbered, want) {
			t.Errorf("numbered diff missing %q:\n%s", want, numbered)
		}
	}
	lastHunk := f.Hunks[1]
	lastLine := lastHunk.Lines[len(lastHunk.Lines)-1]
	if lastLine.Text != "last new" || !lastLine.NoEOL {
		t.Errorf("final no-newline marker was not attached: %#v", lastLine)
	}
	comment := finding.Finding{Path: path, StartLine: 2, EndLine: 6}
	finding.Anchor(&comment, input.Diff)
	if !comment.Inline || comment.StartLine != 2 || comment.EndLine != 6 {
		t.Errorf("incorrect inline comment anchor: %#v", comment)
	}
}

func TestPrepareWorktreeUsesShortSubmoduleDiffs(t *testing.T) {
	module := initRepo(t)
	runGit(t, module, "commit", "--allow-empty", "-m", "initial module commit")
	base := gitOutput(t, module, "rev-parse", "HEAD")
	runGit(t, module, "commit", "--allow-empty", "-m", "next module commit")
	head := gitOutput(t, module, "rev-parse", "HEAD")

	dir := initRepo(t)
	runGit(t, dir, "config", "diff.submodule", "log")
	runGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "--", module, "z-module")
	checkout := filepath.Join(dir, "z-module")
	runGit(t, checkout, "checkout", base)
	writeFile(t, dir, "a.txt", "old\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, "a.txt", "new\n")
	runGit(t, checkout, "checkout", head)
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	files := input.Diff.Files
	if len(files) != 2 || files[0].Path != "a.txt" || files[1].Path != "z-module" || files[1].Added != 1 || files[1].Deleted != 1 {
		t.Fatalf("expected text and short submodule diffs:\n%s", numberedDiffFiles(files))
	}
}

func TestPrepareWorktreeExcludesSensitiveChanges(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, ".env", "SYNTHETIC_MODIFIED_BASE\n")
	writeFile(t, dir, "cfg/.npmrc", "SYNTHETIC_DELETED\n")
	writeFile(t, dir, "old space.KEY", "SYNTHETIC_RENAMED_FROM\n")
	writeFile(t, dir, "before.txt", "SYNTHETIC_RENAMED_TO\n")
	writeFile(t, dir, ".env.rules/AGENTS.md", "SYNTHETIC_REPOSITORY_RULES\n")
	runGit(t, dir, "add", "-f", ".")
	runGit(t, dir, "commit", "-m", "initial")
	writeFile(t, dir, ".env", "SYNTHETIC_MODIFIED_HEAD\n++ b/normal.go\n")
	if err := os.Remove(filepath.Join(dir, "cfg", ".npmrc")); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "mv", "old space.KEY", "after.txt")
	runGit(t, dir, "mv", "before.txt", "new space.PEM")
	writeFile(t, dir, "nested/.env.local", "SYNTHETIC_UNTRACKED\n")
	writeFile(t, dir, "nested/normal.go", "package normal\n")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: filepath.Join(dir, "nested")})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(input.Rules) != 0 {
		t.Fatalf("sensitive repository rules retained: %#v", input.Rules)
	}
	want := map[string]diff.Status{
		".env": diff.StatusModified, "cfg/.npmrc": diff.StatusDeleted, "after.txt": diff.StatusRenamed,
		"new space.PEM": diff.StatusRenamed, "nested/.env.local": diff.StatusAdded,
	}
	for _, f := range input.Diff.Excluded() {
		if f.ExcludedReason != "sensitive path" || len(f.Hunks) != 0 || f.ChangedLines() != 0 || f.Status != want[f.Path] {
			t.Fatalf("unexpected exclusion: %+v", f)
		}
		delete(want, f.Path)
	}
	if len(want) != 0 {
		t.Fatalf("missing exclusions: %v", want)
	}
	reviewed := input.Diff.Reviewed()
	if len(reviewed) != 1 || reviewed[0].Path != "nested/normal.go" || !strings.Contains(numberedDiffFiles(reviewed), "package normal") {
		t.Fatalf("normal file not reviewed: %s", numberedDiffFiles(reviewed))
	}
}

func TestPrepareWorktreeDoesNotReadUntrackedSymlinks(t *testing.T) {
	dir, outside := initRepo(t), t.TempDir()
	writeFile(t, outside, "outside.txt", "SYNTHETIC_OUTSIDE\n")
	writeFile(t, dir, ".env", "SYNTHETIC_INSIDE_SENSITIVE\n")
	for link, target := range map[string]string{"outside-link": filepath.Join(outside, "outside.txt"), "sensitive-link": ".env"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create symlink: %v", err)
			}
			t.Fatal(err)
		}
	}
	writeFile(t, dir, "normal.go", "package normal\n")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	patch := numberedDiffFiles(input.Diff.Reviewed())
	if len(input.Diff.Reviewed()) != 1 || !strings.Contains(patch, "package normal") || strings.Contains(patch, "SYNTHETIC_") {
		t.Fatalf("unexpected reviewed diff:\n%s", patch)
	}
}

func TestRangeReadmeUsesMergeBase(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "Readme.rst", "base purpose")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "Readme.rst", "changed purpose")
	runGit(t, dir, "commit", "-am", "head")
	input, cleanup, err := Prepare(t.Context(), Options{RepoDir: dir, Base: "HEAD^", Head: "HEAD", FSBackend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Readme != "base purpose" || len(input.Rules) != 0 {
		t.Fatalf("unexpected project background %q or rules %#v", input.Readme, input.Rules)
	}
}

func TestPrepareRangeReusesDetachedWorktree(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	baseBytes, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	base := string(baseBytes[:40])
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: base, Head: "HEAD", FSBackend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if input.Mode != ModeRange || input.RepoDir == dir || input.MainDir != dir {
		t.Fatalf("bad range input: %#v", input)
	}
	if _, err := os.Stat(filepath.Join(input.RepoDir, "a.txt")); err != nil {
		t.Fatalf("head file missing in temporary worktree: %v", err)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Path != "a.txt" {
		t.Fatalf("bad range diff: %#v", input.Diff)
	}
	worktree := input.RepoDir
	cleanup()
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("managed worktree not retained: %v", err)
	}
}

func TestPrepareWorktreeWithoutCommitsUsesEmptyTree(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Base != emptyTree {
		t.Fatalf("base %s is not the empty tree", input.Base)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Status != "added" {
		t.Fatalf("bad no-commit diff: %#v", input.Diff)
	}
}

func TestPrepareWorktreePreservesRepositoryRootAlias(t *testing.T) {
	dir := initRepo(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
	writeFile(t, dir, "normal.go", "package normal\n")
	input, cleanup, err := Prepare(t.Context(), Options{RepoDir: alias})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.RepoDir != alias || input.MainDir != alias || len(input.Diff.Reviewed()) != 1 {
		t.Fatalf("expected the repository alias and a reviewed file, got %q / %q and %d files", input.RepoDir, input.MainDir, len(input.Diff.Reviewed()))
	}
}

func TestLoadRulesSkipsTrackedSymlinks(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "AGENTS.md", "repo rules\n")
	writeFile(t, dir, "link-target.txt", "AGENTS.md")
	runGit(t, dir, "add", "AGENTS.md")
	blob := gitOutput(t, dir, "hash-object", "-w", "link-target.txt")
	runGit(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+blob+",CLAUDE.md")
	runGit(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+blob+",README.md")
	runGit(t, dir, "commit", "-m", "rules")
	rules, readme, err := loadRepositoryContext(t.Context(), dir, "HEAD", true)
	if err != nil {
		t.Fatal(err)
	}
	if readme != "" || len(rules) != 1 || rules[0].Path != "AGENTS.md" || !strings.Contains(rules[0].Content, "repo rules") {
		t.Fatalf("expected only the regular rules file: %#v", rules)
	}
}

func TestPrepareWorktreePreservesConfiguredTextconv(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, ".gitattributes", "*.dat diff=fixture\n")
	runGit(t, dir, "config", "diff.fixture.textconv", "git hash-object")
	writeFile(t, dir, "fixture.dat", "old\x00binary data")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "fixture.dat", "new\x00binary data")
	want := gitOutput(t, dir, "hash-object", "fixture.dat")
	input, cleanup, err := Prepare(t.Context(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if got := numberedDiffFiles(input.Diff.Reviewed()); !strings.Contains(got, want) {
		t.Fatalf("expected converted content in the review diff:\n%s", got)
	}
}

func TestPrepareWorktreeAllowsRawRecordsWithoutTextconvHunks(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, ".gitattributes", "*.dat diff=fixture\n")
	runGit(t, dir, "config", "diff.fixture.textconv", "echo unchanged && :")
	writeFile(t, dir, "a.dat", "old\x00binary data")
	writeFile(t, dir, "b.txt", "before\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	writeFile(t, dir, "a.dat", "new\x00binary data")
	input, cleanup, err := Prepare(t.Context(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if len(input.Diff.Files) != 0 {
		t.Fatalf("expected no patch after conversion, got %v", input.Diff.Files)
	}

	writeFile(t, dir, "b.txt", "reviewable change\n")
	input, cleanup, err = Prepare(t.Context(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	reviewed := input.Diff.Reviewed()
	if len(reviewed) != 1 || reviewed[0].Path != "b.txt" || !strings.Contains(numberedDiffFiles(reviewed), "reviewable change") {
		t.Fatalf("expected only the reviewable change:\n%s", numberedDiffFiles(reviewed))
	}
}

func TestTargetReviewPaths(t *testing.T) {
	raw := strings.Join([]string{":100644 100644 0000000 0000000 R100", ".env.old", "config.txt", ":100644 100644 0000000 0000000 M", "public.txt", ""}, "\x00")
	set, err := parseReviewPaths(raw)
	if err != nil {
		t.Fatal(err)
	}
	input := ReviewInput{Diff: set}
	if len(set.Files) != 1 || len(set.Reviewed()) != 0 || strings.Join(input.SensitivePaths(), ",") != ".env.old,config.txt" {
		t.Fatal(set.Files)
	}
}

func TestParseReviewDiffDistinguishesSharedDestinationsAndDeduplicatesSensitivePaths(t *testing.T) {
	raw := strings.Join([]string{
		":100644 100644 0000000 0000000 T", ".env.type",
		":100644 100644 0000000 0000000 R100", ".env.old", "config.txt",
		":120000 000000 0000000 0000000 D", "config.txt",
		":100644 100644 0000000 0000000 R100", "ordinary.txt", "public.txt",
		":120000 000000 0000000 0000000 D", "public.txt",
	}, "\x00")
	patch := strings.Join([]string{
		"diff --git a/.env.type b/.env.type", "deleted file mode 100644", "diff --git a/.env.type b/.env.type", "new file mode 120000",
		"diff --git a/.env.old b/config.txt", "rename from .env.old", "rename to config.txt",
		"diff --git a/config.txt b/config.txt", "deleted file mode 120000",
		"diff --git a/ordinary.txt b/public.txt", "rename from ordinary.txt", "rename to public.txt",
		"diff --git a/public.txt b/public.txt", "deleted file mode 120000",
	}, "\n")
	set, err := parseReviewDiff(raw + "\x00\x00" + patch)
	if err != nil {
		t.Fatal(err)
	}
	excluded := set.Excluded()
	if len(excluded) != 2 || excluded[0].Path != ".env.type" || excluded[1].Path != "config.txt" || excluded[1].OldPath != ".env.old" {
		t.Fatalf("unexpected sensitive exclusions: %#v", excluded)
	}
	reviewed := set.Reviewed()
	if len(reviewed) != 2 || reviewed[0].Status != diff.StatusRenamed || reviewed[0].OldPath != "ordinary.txt" ||
		reviewed[1].Status != diff.StatusDeleted || reviewed[1].OldPath != "" {
		t.Fatalf("unexpected ordinary changes: %#v", reviewed)
	}
}

func TestLargeUntrackedFileExcludedBeforeReading(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")
	big := make([]byte, 1024*1024+1)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, f := range input.Diff.Files {
		if f.Path == "big.txt" {
			if f.ExcludedReason != "size limit" || len(f.Hunks) != 0 {
				t.Fatalf("bad big file: %#v", f)
			}
			return
		}
	}
	t.Fatal("big untracked file missing")
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out[:len(out)-1])
}

func cloneRepo(t *testing.T, origin string) string {
	t.Helper()
	parent := t.TempDir()
	clone := filepath.Join(parent, "clone")
	cmd := exec.Command("git", "clone", origin, clone)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %s", out)
	}
	return clone
}

func prFixture(t *testing.T) (clone, base, head string) {
	t.Helper()
	origin := initRepo(t)
	writeFile(t, origin, "AGENTS.md", "base rules\n")
	writeFile(t, origin, "a.txt", "one\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base")
	base = gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "a.txt", "one\ntwo\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "head")
	head = gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	runGit(t, origin, "reset", "--hard", base)
	return cloneRepo(t, origin), base, head
}

func TestPreparePRFetchesPullRefAndUsesRangeWorktree(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	clone, base, head := prFixture(t)
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1, Title: "title", Body: "body", Author: "alice"}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: head, BaseSHA: base, FSBackend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if input.Mode != ModePR || input.MainDir != clone || input.RepoDir == clone {
		t.Fatalf("bad PR input: %#v", input)
	}
	if input.Base != base || input.Head != head {
		t.Fatalf("bad PR range: base=%s head=%s", input.Base, input.Head)
	}
	if input.PR == nil || input.PR.Title != "title" || input.PR.Author != "alice" || input.PR.Number != 1 {
		t.Fatalf("PR metadata missing: %#v", input.PR)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Path != "a.txt" {
		t.Fatalf("bad PR diff: %#v", input.Diff)
	}
	data, err := os.ReadFile(filepath.Join(input.RepoDir, "a.txt"))
	if err != nil || strings.ReplaceAll(string(data), "\r\n", "\n") != "one\ntwo\n" {
		t.Fatalf("temporary worktree does not contain PR head: %q %v", data, err)
	}
	worktree := input.RepoDir
	cleanup()
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("managed worktree not retained: %v", err)
	}
}

func TestPreparePRGeneratedAttrsComeFromReviewedCommit(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	origin := initRepo(t)
	writeFile(t, origin, "other.go", "package main\n\nfunc other() int { return 1 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, ".gitattributes", "gen.go linguist-generated\n")
	writeFile(t, origin, "gen.go", "package main\n\nfunc generated() int { return 2 }\n")
	writeFile(t, origin, "other.go", "package main\n\nfunc other() int { return 3 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "head")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	runGit(t, origin, "reset", "--hard", base)
	clone := cloneRepo(t, origin)
	writeFile(t, clone, ".gitattributes", "other.go linguist-generated\n")

	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, HeadSHA: head, BaseSHA: base})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	byPath := map[string]*diff.File{}
	for _, f := range input.Diff.Files {
		byPath[f.Path] = f
	}
	if byPath["gen.go"] == nil || byPath["gen.go"].ExcludedReason != "generated" {
		t.Fatalf("gen.go was not excluded as generated: %#v", byPath["gen.go"])
	}
	if byPath["other.go"] == nil || byPath["other.go"].ExcludedReason != "" {
		t.Fatalf("other.go inherited the main checkout's uncommitted attributes: %#v", byPath["other.go"])
	}
}

func TestPreparePRRejectsChangedHead(t *testing.T) {
	clone, base, head := prFixture(t)
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	_, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: base, BaseSHA: base})
	if cleanup != nil {
		cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "PR head changed while fetching; run again") {
		t.Fatalf("expected changed-head error, got %v", err)
	}
	if head == base {
		t.Fatal("fixture did not create distinct head")
	}
}

func TestPreparePRFetchesMissingBaseSHA(t *testing.T) {
	origin := initRepo(t)
	writeFile(t, origin, "a.txt", "one\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base")
	mergeBase := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "a.txt", "one\ntwo\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "head")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	runGit(t, origin, "reset", "--hard", mergeBase)
	clone := cloneRepo(t, origin)
	writeFile(t, origin, "base-only.txt", "base branch advanced\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base branch advanced")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	if exec.Command("git", "-C", clone, "cat-file", "-e", base+"^{commit}").Run() == nil {
		t.Fatal("fixture unexpectedly already has base commit")
	}
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: head, BaseSHA: base})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Base != mergeBase {
		t.Fatalf("base %s is not merge-base %s", input.Base, mergeBase)
	}
	for _, f := range input.Diff.Files {
		if f.Path == "base-only.txt" {
			t.Fatalf("base-only file entered the PR diff: %#v", input.Diff)
		}
	}
}

func writePostCheckoutHook(t *testing.T, hookPath, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		t.Fatal(err)
	}
	quoted := "'" + strings.ReplaceAll(filepath.ToSlash(marker), "'", `'"'"'`) + "'"
	script := "#!/bin/sh\nprintf '%s\\n' fired > " + quoted + "\n"
	if err := os.WriteFile(hookPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRangeDoesNotRunHooks(t *testing.T) {
	tests := []struct {
		name    string
		install func(t *testing.T, repo, marker string)
	}{
		{
			name: "dot-git-hooks",
			install: func(t *testing.T, repo, marker string) {
				writePostCheckoutHook(t, filepath.Join(repo, ".git", "hooks", "post-checkout"), marker)
			},
		},
		{
			name: "core-hooks-path",
			install: func(t *testing.T, repo, marker string) {
				hooksDir := t.TempDir()
				writePostCheckoutHook(t, filepath.Join(hooksDir, "post-checkout"), marker)
				runGit(t, repo, "config", "core.hooksPath", hooksDir)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			writeFile(t, repo, "a.txt", "one\n")
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "base")
			base := strings.TrimSpace(gitOutput(t, repo, "rev-parse", "HEAD"))
			writeFile(t, repo, "a.txt", "one\ntwo\n")
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "head")

			marker := filepath.Join(t.TempDir(), "hook-fired")
			tc.install(t, repo, marker)

			control := filepath.Join(t.TempDir(), "control-worktree")
			cmd := exec.Command("git", "-C", repo, "worktree", "add", "--detach", control, "HEAD")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("control git worktree add: %s", out)
			}
			if _, err := os.Stat(marker); err != nil {
				if os.IsNotExist(err) {
					t.Skipf("post-checkout hook did not fire in control: %v", err)
				}
				t.Fatalf("stat control marker: %v", err)
			}
			cmd = exec.Command("git", "-C", repo, "worktree", "remove", "--force", control)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("control git worktree remove: %s", out)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}

			restore := store.SetCacheDirForTest(t.TempDir())
			defer restore()
			input, cleanup, err := Prepare(context.Background(), Options{RepoDir: repo, Base: base, Head: "HEAD"})
			if err != nil {
				t.Fatal(err)
			}
			if input.Mode != ModeRange {
				t.Fatalf("bad mode: %#v", input)
			}
			cleanup()
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("post-checkout hook ran during hardened prepare: %v", err)
			}
		})
	}
}

func preparePRForTest(t *testing.T, clone, base, head, since, sinceMB string) (*ReviewInput, func()) {
	t.Helper()
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: head, BaseSHA: base, Since: since, SinceMergeBase: sinceMB})
	if err != nil {
		t.Fatal(err)
	}
	return input, cleanup
}

func TestPreparePRIncrementalLinearCommit(t *testing.T) {
	clone, base, h0 := prFixture(t)
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: h0, BaseSHA: base})
	if err != nil {
		t.Fatal(err)
	}
	mergeBase := input.MergeBase
	cleanup()
	origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
	runGit(t, origin, "checkout", h0)
	writeFile(t, origin, "b.txt", "new\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "incremental")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	input, cleanup = preparePRForTest(t, clone, base, head, h0, mergeBase)
	defer cleanup()
	if input.Since != h0 || input.Base != h0 || input.MergeBase != mergeBase || input.Anchor == nil {
		t.Fatalf("incremental input %#v", input)
	}
	if len(input.Diff.Files) != 1 || input.Diff.Files[0].Path != "b.txt" {
		t.Fatalf("incremental diff %#v", input.Diff.Files)
	}
	if len(input.Anchor.Files) != 2 {
		t.Fatalf("anchor diff %#v", input.Anchor.Files)
	}
}

func TestPreparePRIncrementalInheritsFullDiffExclusions(t *testing.T) {
	origin := initRepo(t)
	fixture := strings.Repeat("SYNTHETIC_CONFIG_LINE\n", 10)
	writeFile(t, origin, ".env", fixture)
	runGit(t, origin, "add", "-f", ".env")
	runGit(t, origin, "commit", "-m", "base")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "mv", ".env", "config.txt")
	runGit(t, origin, "commit", "-m", "rename")
	since := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "config.txt", fixture+"update\n")
	writeFile(t, origin, "normal.go", "package normal\n")
	runGit(t, origin, "add", "config.txt", "normal.go")
	runGit(t, origin, "commit", "-m", "incremental")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)

	input, cleanup := preparePRForTest(t, cloneRepo(t, origin), base, head, since, base)
	defer cleanup()
	if input.Since != since || input.Anchor == nil {
		t.Fatalf("expected an incremental comparison with a full anchor, got since=%q and reason=%q", input.Since, input.FullReason)
	}
	if got := strings.Join(input.SensitivePaths(), ","); got != ".env,config.txt" {
		t.Fatalf("expected both sensitive rename paths, got %q", got)
	}
	for _, set := range []*diff.Set{input.Anchor, input.Diff} {
		excluded := set.Excluded()
		if len(excluded) != 1 || excluded[0].Path != "config.txt" || excluded[0].ExcludedReason != sensitivePathReason || len(excluded[0].Hunks) != 0 {
			t.Fatalf("expected metadata-only exclusion: %+v", excluded)
		}
		if got := numberedDiffFiles(set.Reviewed()); strings.Contains(got, "SYNTHETIC_") || !strings.Contains(got, "package normal") {
			t.Fatalf("unexpected review contents:\n%s", got)
		}
	}
}

func TestPreparePRIncrementalReportsExclusionsInFullAnchor(t *testing.T) {
	origin := initRepo(t)
	runGit(t, origin, "commit", "--allow-empty", "-m", "base")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, ".env", "SYNTHETIC_RENAMED\n")
	writeFile(t, origin, "temporary.key", "SYNTHETIC_DELETED\n")
	runGit(t, origin, "add", "-f", ".env", "temporary.key")
	runGit(t, origin, "commit", "-m", "add sensitive files")
	since := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "mv", ".env", "settings.txt")
	runGit(t, origin, "rm", "temporary.key")
	runGit(t, origin, "commit", "-m", "rename and delete")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)

	input, cleanup := preparePRForTest(t, cloneRepo(t, origin), base, head, since, base)
	defer cleanup()
	if input.Since != since || input.Anchor == nil {
		t.Fatalf("expected an incremental comparison with a full anchor, got since=%q and reason=%q", input.Since, input.FullReason)
	}
	for _, set := range []*diff.Set{input.Diff, input.Anchor} {
		if len(set.Reviewed()) != 0 {
			t.Fatalf("sensitive paths appeared as reviewed: %s", numberedDiffFiles(set.Reviewed()))
		}
		excluded := set.Excluded()
		if len(excluded) != 2 || excluded[0].Path != "settings.txt" || excluded[1].Path != "temporary.key" {
			t.Fatalf("missing exclusion entries: %+v", excluded)
		}
		for _, f := range excluded {
			if f.ExcludedReason != sensitivePathReason || len(f.Hunks) != 0 {
				t.Fatalf("expected metadata-only exclusion: %+v", f)
			}
		}
	}
}

func TestPreparePRIncrementalUsesItsOwnSizeLimit(t *testing.T) {
	origin := initRepo(t)
	runGit(t, origin, "commit", "--allow-empty", "-m", "base")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	large := strings.Repeat("a line of text\n", 3001)
	writeFile(t, origin, "large.txt", large)
	runGit(t, origin, "add", "large.txt")
	runGit(t, origin, "commit", "-m", "large change")
	since := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "large.txt", large+"small incremental change\n")
	runGit(t, origin, "commit", "-am", "small change")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)

	input, cleanup := preparePRForTest(t, cloneRepo(t, origin), base, head, since, base)
	defer cleanup()
	if input.Since != since || input.Anchor == nil {
		t.Fatalf("expected an incremental comparison with a full anchor, got since=%q and reason=%q", input.Since, input.FullReason)
	}
	excluded := input.Anchor.Excluded()
	if len(excluded) != 1 || excluded[0].Path != "large.txt" || excluded[0].ExcludedReason != "size limit" {
		t.Fatalf("expected the size limit in the full comparison: %+v", excluded)
	}
	if got := numberedDiffFiles(input.Diff.Reviewed()); !strings.Contains(got, "small incremental change") {
		t.Fatalf("missing the incremental edit:\n%s", got)
	}
}

func TestPreparePRIncrementalFallbacks(t *testing.T) {
	clone, base, head := prFixture(t)
	input, cleanup := preparePRForTest(t, clone, base, head, head, "")
	if input.FullReason != "no new commits since the last published review" {
		t.Fatalf("same head reason %q", input.FullReason)
	}
	cleanup()
	input, cleanup = preparePRForTest(t, clone, base, head, base, "wrong-merge-base")
	if input.FullReason != "merge base changed since the last published review" {
		t.Fatalf("bad merge-base reason %q", input.FullReason)
	}
	cleanup()
}

func TestPreparePRIncrementalForcePushFallback(t *testing.T) {
	clone, base, h0 := prFixture(t)
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: h0, BaseSHA: base})
	if err != nil {
		t.Fatal(err)
	}
	mergeBase := input.MergeBase
	cleanup()
	origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
	writeFile(t, origin, "force.txt", "force pushed\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "replacement head")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	input, cleanup = preparePRForTest(t, clone, base, head, h0, mergeBase)
	defer cleanup()
	if input.FullReason != "" || input.IncrementalReason != "last reviewed head is not an ancestor (force push)" || input.Since != h0 {
		t.Fatalf("force push incremental reason=%q full=%q since=%q", input.IncrementalReason, input.FullReason, input.Since)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Path != "force.txt" {
		t.Fatalf("force push incremental diff %#v", input.Diff.Reviewed())
	}
}

func TestPreparePRIncrementalMergeCommitFallback(t *testing.T) {
	clone, base, h0 := prFixture(t)
	pr := &PRRef{Owner: "o", Repo: "r", Number: 1}
	input, cleanup, err := PreparePR(context.Background(), PROptions{RepoDir: clone, Remote: "origin", PR: pr, HeadSHA: h0, BaseSHA: base})
	if err != nil {
		t.Fatal(err)
	}
	mergeBase := input.MergeBase
	cleanup()
	origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
	runGit(t, origin, "checkout", "-b", "margo-side", h0)
	writeFile(t, origin, "side.txt", "side\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "side branch")
	runGit(t, origin, "checkout", h0)
	writeFile(t, origin, "mainline.txt", "mainline\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "mainline")
	runGit(t, origin, "merge", "--no-ff", "margo-side", "-m", "merge side")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	input, cleanup = preparePRForTest(t, clone, base, head, h0, mergeBase)
	defer cleanup()
	if input.FullReason != "" || input.IncrementalReason != "merge commits since the last published review" || input.Since != h0 {
		t.Fatalf("merge incremental reason=%q full=%q since=%q", input.IncrementalReason, input.FullReason, input.Since)
	}
	var paths []string
	for _, f := range input.Diff.Reviewed() {
		paths = append(paths, f.Path)
	}
	if len(paths) != 2 || paths[0] != "mainline.txt" || paths[1] != "side.txt" {
		t.Fatalf("merge incremental diff %v", paths)
	}
	if input.Anchor == nil || len(input.Anchor.Reviewed()) != 3 {
		t.Fatalf("merge incremental anchor %#v", input.Anchor)
	}
}

func TestLockRepoRespectsContextCancel(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockRepo(context.Background(), dir)
	if err != nil {
		t.Fatalf("initial lockRepo failed: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := lockRepo(ctx, dir); err == nil {
		t.Fatal("expected lockRepo to return context deadline error while lock is held")
	}
}

func rebaseFixture(t *testing.T, mutateB bool) (clone, base, head1, head2, mb1 string) {
	t.Helper()
	origin := initRepo(t)
	writeFile(t, origin, "a.go", "package a\n\nfunc a() string { return \"a1\" }\n")
	writeFile(t, origin, "b.go", "package b\n\nfunc b() string { return \"b1\" }\n")
	writeFile(t, origin, "c.go", "package c\n\nfunc c() string { return \"c1\" }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base")
	mb1 = gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "a.go", "package a\n\nfunc a() string { return \"a2\" }\n")
	writeFile(t, origin, "b.go", "package b\n\nfunc b() string { return \"b2\" }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "pr changes")
	head1 = gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "branch", "keep-since", head1)
	runGit(t, origin, "reset", "--hard", mb1)
	writeFile(t, origin, "c.go", "package c\n\nfunc c() string { return \"c2\" }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base advances")
	base = gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "a.go", "package a\n\nfunc a() string { return \"a2\" }\n")
	bContent := "package b\n\nfunc b() string { return \"b2\" }\n"
	if mutateB {
		bContent = "package b\n\nfunc b() string { return \"b3\" }\n"
	}
	writeFile(t, origin, "b.go", bContent)
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "rebased pr changes")
	head2 = gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head2)
	runGit(t, origin, "reset", "--hard", base)
	return cloneRepo(t, origin), base, head1, head2, mb1
}

func TestPreparePRIncrementalAfterRebaseWithPatchChange(t *testing.T) {
	clone, base, head1, head2, mb1 := rebaseFixture(t, true)
	input, cleanup := preparePRForTest(t, clone, base, head2, head1, mb1)
	defer cleanup()
	if input.FullReason != "" {
		t.Fatalf("unexpected full review: %q", input.FullReason)
	}
	if input.IncrementalReason == "" || input.Since != head1 {
		t.Fatalf("incremental reason=%q since=%q", input.IncrementalReason, input.Since)
	}
	if input.Base != input.MergeBase || input.Base != base {
		t.Fatalf("base %q merge base %q, want new merge base %q", input.Base, input.MergeBase, base)
	}
	reviewed := input.Diff.Reviewed()
	if len(reviewed) != 1 || reviewed[0].Path != "b.go" {
		t.Fatalf("changed files %#v, want only b.go", reviewed)
	}
	anchorPaths := map[string]bool{}
	for _, f := range input.Anchor.Reviewed() {
		anchorPaths[f.Path] = true
	}
	if !anchorPaths["a.go"] || !anchorPaths["b.go"] {
		t.Fatalf("anchor missing full pull request files: %v", anchorPaths)
	}
}

func TestPreparePRIncrementalAfterPureRebaseHasNoReviewedFiles(t *testing.T) {
	clone, base, head1, head2, mb1 := rebaseFixture(t, false)
	input, cleanup := preparePRForTest(t, clone, base, head2, head1, mb1)
	defer cleanup()
	if input.FullReason != "" || input.IncrementalReason == "" {
		t.Fatalf("full=%q incremental=%q", input.FullReason, input.IncrementalReason)
	}
	if len(input.Diff.Reviewed()) != 0 {
		t.Fatalf("pure rebase should keep no reviewed files, got %#v", input.Diff.Reviewed())
	}
	if input.Anchor == nil || len(input.Anchor.Reviewed()) != 2 {
		t.Fatalf("anchor should cover the whole pull request: %#v", input.Anchor)
	}
}

func TestPreparePRIncrementalAfterMergeOfNewBase(t *testing.T) {
	clone, base, head1, head2, mb1 := rebaseFixture(t, true)
	_ = head2
	origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
	runGit(t, origin, "checkout", head1)
	runGit(t, origin, "merge", "--no-ff", base, "-m", "merge new base")
	writeFile(t, origin, "a.go", "package a\n\nfunc a() string { return \"a3\" }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "more a.go")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	input, cleanup := preparePRForTest(t, clone, base, head, head1, mb1)
	defer cleanup()
	if input.FullReason != "" || input.IncrementalReason == "" {
		t.Fatalf("full=%q incremental=%q", input.FullReason, input.IncrementalReason)
	}
	reviewed := input.Diff.Reviewed()
	if len(reviewed) != 1 || reviewed[0].Path != "a.go" {
		t.Fatalf("changed files %#v, want only a.go", reviewed)
	}
}

func TestPreparePRRebaseKeepsPreviouslyGeneratedUnreviewedFile(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	origin := initRepo(t)
	writeFile(t, origin, "keep.go", "package keep\n\nfunc keep() int { return 1 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base")
	mb1 := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, ".gitattributes", "gen.go linguist-generated\n")
	writeFile(t, origin, "gen.go", "package gen\n\nfunc generated() int { return 1 }\n")
	writeFile(t, origin, "keep.go", "package keep\n\nfunc keep() int { return 2 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "pr with generated file")
	head1 := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "branch", "keep-since", head1)
	runGit(t, origin, "reset", "--hard", mb1)
	writeFile(t, origin, "extra.go", "package extra\n\nfunc extra() int { return 1 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "base advances")
	base := gitOutput(t, origin, "rev-parse", "HEAD")
	writeFile(t, origin, "gen.go", "package gen\n\nfunc generated() int { return 1 }\n")
	writeFile(t, origin, "keep.go", "package keep\n\nfunc keep() int { return 2 }\n")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "rebased without generated attr")
	head2 := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head2)
	runGit(t, origin, "reset", "--hard", base)
	clone := cloneRepo(t, origin)

	input, cleanup := preparePRForTest(t, clone, base, head2, head1, mb1)
	defer cleanup()
	if input.FullReason != "" || input.IncrementalReason == "" {
		t.Fatalf("full=%q incremental=%q", input.FullReason, input.IncrementalReason)
	}
	reviewed := map[string]bool{}
	for _, f := range input.Diff.Reviewed() {
		reviewed[f.Path] = true
	}
	if !reviewed["gen.go"] {
		t.Fatalf("previously generated unreviewed file was dropped after rebase: %#v", reviewed)
	}
	if reviewed["keep.go"] {
		t.Fatalf("unchanged reviewed file was reopened after rebase: %#v", reviewed)
	}
}

func TestPreparePRRebaseWithoutSinceMergeBaseStaysFull(t *testing.T) {
	clone, base, head1, head2, mb1 := rebaseFixture(t, true)
	_ = mb1
	input, cleanup := preparePRForTest(t, clone, base, head2, head1, "")
	defer cleanup()
	if input.FullReason == "" || input.Since != "" || input.IncrementalReason != "" {
		t.Fatalf("missing merge base must stay a full review: full=%q since=%q incremental=%q", input.FullReason, input.Since, input.IncrementalReason)
	}
}

func TestPrepareBaseWithoutHeadReviewsWorktreeAgainstMergeBase(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "AGENTS.md", "base rules\n")
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := gitOutput(t, dir, "rev-parse", "HEAD")
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "committed")
	writeFile(t, dir, "b.txt", "staged\n")
	runGit(t, dir, "add", "b.txt")
	writeFile(t, dir, "a.txt", "one\ntwo\nunstaged\n")
	writeFile(t, dir, "new.txt", "untracked\n")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Mode != ModeWorktree || input.RepoDir != dir || input.MainDir != dir {
		t.Fatalf("base-only review must stay in the working tree: %#v", input)
	}
	if input.Base != base || input.MergeBase != base {
		t.Fatalf("base %q merge base %q, want %q", input.Base, input.MergeBase, base)
	}
	paths := map[string]bool{}
	for _, f := range input.Diff.Reviewed() {
		paths[f.Path] = true
	}
	if !paths["a.txt"] || !paths["b.txt"] || !paths["new.txt"] {
		t.Fatalf("committed, staged, unstaged and untracked changes must all be reviewed: %#v", paths)
	}
	if patch := numberedDiffFiles(input.Diff.Reviewed()); !strings.Contains(patch, "unstaged") || !strings.Contains(patch, "untracked") {
		t.Fatalf("working tree content missing from the diff:\n%s", patch)
	}
	if len(input.Rules) != 1 || input.Rules[0].Path != "AGENTS.md" {
		t.Fatalf("rules must be loaded from the base revision: %#v", input.Rules)
	}
}

func TestPrepareBaseWithoutHeadUsesMergeBaseForDivergedBase(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "root")
	root := gitOutput(t, dir, "rev-parse", "HEAD")
	runGit(t, dir, "checkout", "-b", "side")
	writeFile(t, dir, "side.txt", "side\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "side")
	side := gitOutput(t, dir, "rev-parse", "HEAD")
	runGit(t, dir, "checkout", "-")
	writeFile(t, dir, "main.txt", "main\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "mainline")
	writeFile(t, dir, "dirty.txt", "dirty\n")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: side})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Mode != ModeWorktree || input.Base != root || input.MergeBase != root {
		t.Fatalf("diverged base must resolve to the merge base: mode=%v base=%q merge base=%q want %q", input.Mode, input.Base, input.MergeBase, root)
	}
	paths := map[string]bool{}
	for _, f := range input.Diff.Reviewed() {
		paths[f.Path] = true
	}
	if !paths["main.txt"] || !paths["dirty.txt"] || paths["side.txt"] {
		t.Fatalf("unexpected reviewed paths: %#v", paths)
	}
}

func TestPrepareRangeWithHeadIgnoresWorkingTreeChanges(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := gitOutput(t, dir, "rev-parse", "HEAD")
	writeFile(t, dir, "a.txt", "one\ntwo\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")
	writeFile(t, dir, "a.txt", "one\ntwo\nunstaged\n")
	writeFile(t, dir, "new.txt", "untracked\n")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: base, Head: "HEAD", FSBackend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Mode != ModeRange || input.RepoDir == dir {
		t.Fatalf("range mode must keep using a detached worktree: %#v", input)
	}
	reviewed := input.Diff.Reviewed()
	if len(reviewed) != 1 || reviewed[0].Path != "a.txt" {
		t.Fatalf("range mode must review committed changes only: %#v", reviewed)
	}
	if patch := numberedDiffFiles(reviewed); strings.Contains(patch, "unstaged") || strings.Contains(patch, "untracked") {
		t.Fatalf("working tree changes leaked into the range diff:\n%s", patch)
	}
}

func TestPrepareBaseWithoutCommitsFails(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "one\n")
	_, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir, Base: "HEAD"})
	if cleanup != nil {
		cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "--base") {
		t.Fatalf("expected an explicit --base error in a repository without commits, got %v", err)
	}
}

func TestParseReviewDiffHandlesCopyTypeChangeAndExpandedSecrets(t *testing.T) {
	raw := strings.Join([]string{
		":100644 100644 0000000 0000000 C100", ".ssh/id_ed25519", "docs/key_copy.txt",
		":100644 100644 0000000 0000000 C095", "templates/plain.ini", "home/.pypirc",
		":100644 100644 0000000 0000000 R100", "keys/id_dsa", "public/moved.txt",
		":100644 100644 0000000 0000000 M", "ci/_netrc",
		":100644 100644 0000000 0000000 A", "docker/.dockercfg",
		":100644 100644 0000000 0000000 C100", "src/a.go", "src/b.go",
		":100644 120000 0000000 0000000 T", "link.txt",
	}, "\x00")
	patch := strings.Join([]string{
		"diff --git a/.ssh/id_ed25519 b/docs/key_copy.txt",
		"similarity index 100%",
		"copy from .ssh/id_ed25519",
		"copy to docs/key_copy.txt",
		"diff --git a/templates/plain.ini b/home/.pypirc",
		"similarity index 95%",
		"copy from templates/plain.ini",
		"copy to home/.pypirc",
		"--- a/templates/plain.ini",
		"+++ b/home/.pypirc",
		"@@ -1 +1 @@",
		"-a",
		"+secret",
		"diff --git a/keys/id_dsa b/public/moved.txt",
		"similarity index 100%",
		"rename from keys/id_dsa",
		"rename to public/moved.txt",
		"diff --git a/ci/_netrc b/ci/_netrc",
		"--- a/ci/_netrc",
		"+++ b/ci/_netrc",
		"@@ -1 +1 @@",
		"-old",
		"+new",
		"diff --git a/docker/.dockercfg b/docker/.dockercfg",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/docker/.dockercfg",
		"@@ -0,0 +1 @@",
		"+auth",
		"diff --git a/src/a.go b/src/b.go",
		"similarity index 100%",
		"copy from src/a.go",
		"copy to src/b.go",
		"diff --git a/link.txt b/link.txt",
		"deleted file mode 100644",
		"--- a/link.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-old content",
		"diff --git a/link.txt b/link.txt",
		"new file mode 120000",
		"--- /dev/null",
		"+++ b/link.txt",
		"@@ -0,0 +1 @@",
		"+target.txt",
	}, "\n")
	set, err := parseReviewDiff(raw + "\x00\x00" + patch)
	if err != nil {
		t.Fatal(err)
	}
	wantExcluded := map[string]string{
		"docs/key_copy.txt": ".ssh/id_ed25519",
		"home/.pypirc":      "templates/plain.ini",
		"public/moved.txt":  "keys/id_dsa",
		"ci/_netrc":         "",
		"docker/.dockercfg": "",
	}
	for _, f := range set.Excluded() {
		wantOld, ok := wantExcluded[f.Path]
		if !ok || f.ExcludedReason != sensitivePathReason || f.OldPath != wantOld || len(f.Hunks) != 0 {
			t.Fatalf("unexpected exclusion: %#v", f)
		}
		delete(wantExcluded, f.Path)
	}
	if len(wantExcluded) != 0 {
		t.Fatalf("missing sensitive exclusions: %v", wantExcluded)
	}
	reviewed := set.Reviewed()
	if len(reviewed) != 2 {
		t.Fatalf("got %d reviewed files, want 2: %#v", len(reviewed), reviewed)
	}
	if reviewed[0].Path != "link.txt" || reviewed[0].Status != diff.StatusModified || reviewed[0].Added != 1 || reviewed[0].Deleted != 1 || len(reviewed[0].Hunks) != 2 {
		t.Fatalf("typechange not merged cleanly: %#v", reviewed[0])
	}
	if reviewed[1].Path != "src/b.go" || reviewed[1].Status != diff.StatusCopied || reviewed[1].OldPath != "src/a.go" {
		t.Fatalf("ordinary copy not preserved: %#v", reviewed[1])
	}
}

func TestExcludeFilesChecksBothOldAndNewPaths(t *testing.T) {
	set := &diff.Set{
		Files: []*diff.File{
			{Path: "public.txt", OldPath: "keys/id_ecdsa", Status: diff.StatusRenamed, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1}}},
			{Path: "copied.txt", OldPath: ".ssh/config", Status: diff.StatusCopied, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1}}},
			{Path: "ok.go", Status: diff.StatusModified, Added: 1},
		},
	}
	if err := excludeFiles(set, nil); err != nil {
		t.Fatal(err)
	}
	if len(set.Excluded()) != 2 || len(set.Reviewed()) != 1 || set.Reviewed()[0].Path != "ok.go" {
		t.Fatalf("excludeFiles missed sensitive old paths: excluded=%#v reviewed=%#v", set.Excluded(), set.Reviewed())
	}
	for _, f := range set.Excluded() {
		if f.ExcludedReason != sensitivePathReason || len(f.Hunks) != 0 || f.ChangedLines() != 0 {
			t.Fatalf("sensitive file kept hunks/counts: %#v", f)
		}
	}
}

func TestReadmeFallbackAndTargetOnly(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := initRepo(t)
	writeFile(t, dir, "README.md", " \t\uFEFF \n")
	writeFile(t, dir, "README", "binary\x00text")
	writeFile(t, dir, "README.rst", "\xff")
	writeFile(t, dir, "README.txt", strings.Repeat("x", MaxRuleFileBytes+1))
	writeFile(t, dir, "README.markdown", "base purpose")
	writeFile(t, dir, "AGENTS.md", "rule")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	base := gitOutput(t, dir, "rev-parse", "HEAD")
	writeFile(t, dir, "README.md", "head purpose")
	runGit(t, dir, "commit", "-am", "head")
	rules, readme, err := loadRepositoryContext(t.Context(), dir, base, true)
	if err != nil || readme != "base purpose" || len(rules) != 1 || rules[0].Path != "AGENTS.md" {
		t.Fatalf("unexpected repository context: %q, %d rules, %v", readme, len(rules), err)
	}
	input, err := committedInput(t.Context(), dir, dir, base, PROptions{TargetOnly: true, HeadSHA: gitOutput(t, dir, "rev-parse", "HEAD")})
	if err != nil {
		t.Fatal(err)
	}
	if input.Readme != readme || len(input.Rules) != 0 {
		t.Fatalf("target-only review got %q and %d rules", input.Readme, len(input.Rules))
	}
}
