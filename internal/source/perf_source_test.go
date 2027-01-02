package source

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestCommittedRangeReusesSingleLsTreeAndPreseedsTreeCache(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "AGENTS.md", "Follow repository rules.\n")
	writeFile(t, dir, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule_file":".margo/go.md"}]}`)
	writeFile(t, dir, ".margo/go.md", "Check error handling.\n")
	writeFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "base")
	baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "main.go", "package main\nfunc main() { println(1) }\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "head")
	headSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	calls := recordGitRuns(t)
	input, cleanup, err := Prepare(t.Context(), Options{
		RepoDir:   dir,
		Base:      baseSHA,
		Head:      headSHA,
		FSBackend: "git-tree",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer cleanup()

	lsTreeCount := 0
	for _, args := range calls() {
		if slices.Contains(args, "ls-tree") {
			lsTreeCount++
		}
	}
	if lsTreeCount != 1 {
		t.Fatalf("expected exactly 1 ls-tree subprocess shared by rules/checklists/treeCache, got %d", lsTreeCount)
	}
	if len(input.Rules) != 1 || input.Rules[0].Path != "AGENTS.md" {
		t.Fatalf("unexpected rules: %+v", input.Rules)
	}
	if input.Checklists == nil || len(input.Checklists.Rules) != 1 || !strings.Contains(input.Checklists.Rules[0].Rule, "Check error handling") {
		t.Fatalf("unexpected checklists: %+v", input.Checklists)
	}
	if input.FS == nil || input.FS.Name() != "git-tree" {
		t.Fatalf("expected git-tree backend, got %v", input.FS)
	}
	// Base reads through git-tree backend must work cleanly using the pre-seeded treeCache.
	blob, err := input.FS.ReadBase(context.Background(), "main.go")
	if err != nil || !strings.Contains(blob.Content, "func main() {}") {
		t.Fatalf("ReadBase(main.go) = %+v, %v", blob, err)
	}
}

func TestVerifyGitTreeObjectsBatchCheck(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "hello\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "init")
	sha := gitOutput(t, dir, "rev-parse", "HEAD")

	if err := verifyGitTreeObjects(t.Context(), dir, sha, sha); err != nil {
		t.Fatalf("valid SHAs rejected: %v", err)
	}
	if err := verifyGitTreeObjects(t.Context(), dir, "", sha); err == nil {
		t.Fatal("empty base SHA must fail")
	}
	if err := verifyGitTreeObjects(t.Context(), dir, strings.Repeat("0", 40), sha); err == nil {
		t.Fatal("missing commit SHA must fail")
	}
}
