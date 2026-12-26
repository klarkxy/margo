package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

const flatComment = `{"pr_url":"https://github.com/example/repo/pull/42","pr_source_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","pr_target_commit":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","project_main_language":"Go","side":"right","path":"lib.go","from_line":21,"to_line":23,"note":"check return value","category":"Code Defect","label":1}`

func TestAACRFlatExportGroupsByPRAndRevision(t *testing.T) {
	otherPR := strings.Replace(flatComment, "pull/42", "pull/43", 1)
	otherRev := strings.Replace(flatComment, strings.Repeat("b", 40), strings.Repeat("c", 40), 1)
	negative := strings.NewReplacer(`"label":1`, `"label":0`, "lib.go", "other.go").Replace(flatComment)
	records := []string{flatComment, otherPR, negative, otherRev, flatComment}
	for name, data := range map[string]string{
		"json":    "[" + strings.Join(records, ",") + "]",
		"jsonl":   strings.Join(records, "\n"),
		"wrapped": `{"records":[` + strings.Join(records, ",") + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dataset")
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			all, err := LoadAACRSamples(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(all) != 3 || all[1].PRNumber != 43 || all[2].ID != "example-repo-42-2" {
				t.Fatalf("unexpected PR grouping: %+v", all)
			}
			one, err := selectAACRSample(all, "example-repo-42")
			if err != nil || len(one) != 1 || one[0].Language != "Go" || one[0].Repo != "example/repo" {
				t.Fatalf("selection: %+v %v", one, err)
			}
			c, err := one[0].ToCase(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if c.Base != strings.Repeat("a", 40) || c.Head != strings.Repeat("b", 40) || c.PR != nil {
				t.Fatalf("wrong revision or annotation leaked to PR metadata: %+v", c)
			}
			if len(c.Expected) != 2 || len(c.KnownFalse) != 1 || c.KnownFalse[0].Path != "other.go" ||
				c.Expected[1].ID != "A2" || c.Expected[0].StartLine != 21 || c.Expected[0].EndLine != 23 ||
				c.Expected[0].Summary != "check return value" || c.Expected[0].Kind != "Code Defect" {
				t.Fatalf("incorrect labels: %+v", c)
			}
			if _, err := selectAACRSample(all, "missing"); err == nil {
				t.Fatal("unknown sample must not start the whole dataset")
			}
		})
	}
}

func TestAACRFlatExportInvalidRows(t *testing.T) {
	for _, pair := range [][2]string{
		{`"label":1`, `"label":null`}, {`"label":1`, `"label":2`}, {"right", "left"},
		{`"from_line":21`, `"from_line":0`}, {`"to_line":23`, `"to_line":1`},
		{"example/repo", "../repo"}, {"example/repo", "example/.."}, {"lib.go", ""},
		{strings.Repeat("a", 40), "--config"}, {"pull/42", "issues/42"},
	} {
		var sample AACRSample
		if err := json.Unmarshal([]byte(strings.Replace(flatComment, pair[0], pair[1], 1)), &sample); err == nil {
			t.Errorf("accepted invalid row after replacing %q with %q", pair[0], pair[1])
		}
	}
}

func TestAACRBadSelectionAndFlagsStopBeforeDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(path, []byte(flatComment), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"aacr", path, "--sample", "unknown"},
		{"aacr", path, "--sample="},
		{"aacr", path, "--repo-root", " "},
		{"run", "unused", "--local-repo="},
		{"aacr", path, "--limit", "-1"},
		{"aacr", path, "--search-checkpoint", "-1"},
		{"run", "unused", "--search-checkpoint", "-1"},
		{"run", "unused", "unexpected", "--local-repo", "should-not-fall-back"},
	} {
		if got := run(args); got != 2 {
			t.Errorf("%v: exit %d, want usage error", args, got)
		}
	}
}

func TestAACROfflineNoRemoteFallback(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	s := AACRSample{ID: "absent", Repo: "https://github.com/example/repo.git", Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40),
		Comments: []AACRComment{{Path: "file.go", StartLine: 1}}}
	r, err := runAACRSample(t.Context(), s, "", "unused", t.TempDir(), review.Options{}, store.LogSettings{})
	if err == nil || !strings.Contains(err.Error(), "offline") || r.TotalExpected != 1 || r.Error == "" {
		t.Fatalf("missing local data should fail before model dispatch: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(cache, "eval", "repos")); !os.IsNotExist(err) {
		t.Fatal("missing repo entered clone path")
	}
	root := t.TempDir()
	if got := resolveAACRRepoPath(s, root); got != filepath.Join(root, "example__repo") {
		t.Fatalf("snapshot path: %q", got)
	}
	if err := os.MkdirAll(filepath.Join(root, "example", "repo", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := resolveAACRRepoPath(s, root); got != filepath.Join(root, "example", "repo") {
		t.Fatalf("nested path: %q", got)
	}
	// An invalid path gives a deterministic lookup error even when the
	// test process can read every directory. Only absence allows fallback.
	invalid := root + "\x00"
	if got := resolveAACRRepoPath(s, invalid); got != filepath.Join(invalid, "example", "repo") {
		t.Fatal("lookup error silently selected the archive layout")
	}
	s.Repo = "../other"
	if got := resolveAACRRepoPath(s, root); got != "" {
		t.Fatalf("escaped root: %q", got)
	}
}

func TestAACRSamplePathsStayLocalAndDistinct(t *testing.T) {
	samples, err := finalizeAACRSamples("dataset", []AACRSample{{ID: "."}, {ID: ".."}, {ID: "Example#1"}, {ID: "example-1"}, {ID: "Example-1-2"}})
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, s := range samples {
		name := strings.ToLower(sanitize(s.ID))
		if !filepath.IsLocal(name) || name == "." || used[name] {
			t.Fatalf("unsafe or colliding sample directory %q", name)
		}
		used[name] = true
	}
	root := t.TempDir()
	for _, path := range []string{"../other", filepath.Join(root, "..", "outside")} {
		if got := resolveAACRRepoPath(AACRSample{LocalRepo: path}, root); got != "" {
			t.Fatalf("escaped local_repo: %q", got)
		}
	}
	for _, path := range []string{"child", filepath.Join(root, "child")} {
		if got := resolveAACRRepoPath(AACRSample{LocalRepo: path}, root); got != filepath.Join(root, "child") {
			t.Fatalf("local_repo: %q", got)
		}
	}
}

func TestAACRRootBoundsSeparateGitDirectory(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	root := t.TempDir()
	dir := filepath.Join(root, "checkout")
	metadata := filepath.Join(t.TempDir(), "metadata")
	if err := git(t.Context(), root, "init", "--quiet", "--template=", "--separate-git-dir="+metadata, dir); err != nil {
		t.Fatal(err)
	}
	if err := git(t.Context(), dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	s := AACRSample{ID: "linked", LocalRepo: "checkout", Base: "HEAD", Head: "HEAD",
		Patch: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"}
	_, err := runAACRSample(t.Context(), s, root, "fake", t.TempDir(), review.Options{
		Client: fixtureModel{text: `{"findings":[]}`}, Model: "fake", Plan: "survey",
	}, store.LogSettings{})
	if err == nil || !strings.Contains(err.Error(), "outside --repo-root") {
		t.Fatalf("expected external Git data to be rejected, got %v", err)
	}
}

func TestOfflineSnapshotsRejectGitDirectoryOverrides(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	for _, key := range []string{"GIT_INDEX_FILE", "GIT_DIR", "GIT_OBJECT_DIRECTORY", "GIT_CONFIG_PARAMETERS", "GIT_NAMESPACE"} {
		t.Run(key, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "untouched")
			t.Setenv(key, target)
			_, _, err := localSnapshot(t.Context(), t.TempDir(), "", &Case{Base: "HEAD^", Head: "HEAD"})
			if err == nil || !strings.Contains(err.Error(), "requires "+key+" to be unset") {
				t.Fatalf("local snapshot: %v", err)
			}
			_, _, err = BuildOfflineInputFromAACR(t.Context(), AACRSample{ID: "inline", Patch: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"})
			if err == nil || !strings.Contains(err.Error(), "requires "+key+" to be unset") {
				t.Fatalf("inline patch: %v", err)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("unexpected redirected Git output: %v", err)
			}
		})
	}
}

func TestSnapshotGitConfigOverrides(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "http.version")
	t.Setenv("GIT_CONFIG_KEY_1", "credential.interactive")
	if err := checkSnapshotEnv(); err != nil {
		t.Fatalf("unrelated network configuration: %v", err)
	}
	t.Setenv("GIT_CONFIG_KEY_1", "core.worktree")
	if err := checkSnapshotEnv(); err == nil || !strings.Contains(err.Error(), "GIT_CONFIG_COUNT") {
		t.Fatalf("accepted a worktree override: %v", err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "invalid")
	if err := checkSnapshotEnv(); err == nil {
		t.Fatal("accepted invalid Git configuration count")
	}
}

func TestLocalSnapshotBorrowsOnlyGitObjects(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	ctx := t.Context()
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		s, err := gitOutput(ctx, repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	run("init", "--quiet", "--template=")
	run("-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "base")
	base := run("rev-parse", "HEAD")
	run("-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "head")
	head := run("rev-parse", "HEAD")
	run("remote", "add", "origin", "https://example.invalid/ignored")
	if err := os.WriteFile(filepath.Join(repo, ".git", "shallow"), []byte(base+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TRACE", "1")
	if got := run("-c", "test.path=metadata ", "config", "--get", "test.path"); got != "metadata " {
		t.Errorf("lost trailing whitespace in Git output: %q", got)
	}
	if got := run("rev-parse", "HEAD"); got != head {
		t.Fatalf("Git diagnostics contaminated revision: %q", got)
	}
	patch := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"
	in, cleanup, err := BuildOfflineInputFromAACR(ctx, AACRSample{ID: "trace", Patch: patch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if !commitID.MatchString(in.Base) || !commitID.MatchString(in.Head) || in.Base == in.Head {
		t.Fatal("Git trace corrupted synthetic patch revisions")
	}
	before := run("worktree", "list", "--porcelain")
	dir, release, err := localSnapshot(ctx, repo, "", &Case{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if got, err := gitOutput(ctx, dir, "merge-base", base, head); err != nil || got != base {
		t.Fatalf("merge base: %s %v", got, err)
	}
	if got, err := gitOutput(ctx, dir, "rev-parse", "--is-shallow-repository"); err != nil || got != "true" {
		t.Fatalf("shallow: %s %v", got, err)
	}
	if got, err := gitOutput(ctx, dir, "remote"); err != nil || got != "" {
		t.Fatalf("unexpected remote: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "untracked")); !os.IsNotExist(err) {
		t.Fatal("untracked source copied")
	}
	release()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("snapshot was not cleaned")
	}
	if got := run("worktree", "list", "--porcelain"); got != before {
		t.Fatal("mutated source worktrees")
	}
	if _, _, err := localSnapshot(ctx, repo, "", &Case{Base: base, Head: "--help"}); err == nil {
		t.Fatal("accepted a flag as a revision")
	}
}
