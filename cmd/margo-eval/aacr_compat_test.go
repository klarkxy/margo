package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestAACRLegacyShapeWithExtraRevisionMetadata(t *testing.T) {
	for _, legacy := range []string{
		`"base":"HEAD^","head":"HEAD","comments":[{"path":"x.go","line":1}]`,
		`"base_sha":"HEAD^","head_sha":"HEAD","ground_truth":[]`,
		`"base":"HEAD^","head":"HEAD","known_false":[{"path":"x.go","line":1}]`,
		`"patch":"diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-old\n+new\n"`,
	} {
		for _, extra := range []string{`"pr_source_commit":null`, `"pr_target_commit":"extra"`, `"pr_source_commit":"a","pr_target_commit":"b"`} {
			raw := `{"id":"legacy","repo":"example/repo",` + legacy + "," + extra + "}"
			var sample AACRSample
			if err := json.Unmarshal([]byte(raw), &sample); err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			c, err := sample.ToCase("")
			if err != nil || sample.flat || c.Name != "legacy" {
				t.Fatalf("misclassified %s: %+v, %v", raw, c, err)
			}
			if strings.Contains(legacy, `"comments"`) && (len(c.Expected) != 1 || c.Base != "HEAD^" || c.Head != "HEAD") {
				t.Fatalf("lost PR annotations or revisions: %+v", c)
			}
			if strings.Contains(legacy, `"known_false"`) && len(c.KnownFalse) != 1 {
				t.Fatal("lost known negative")
			}
		}
	}
	var flat map[string]any
	if err := json.Unmarshal([]byte(flatComment), &flat); err != nil {
		t.Fatal(err)
	}
	delete(flat, "pr_source_commit")
	delete(flat, "pr_target_commit")
	b, err := json.Marshal(flat)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &AACRSample{}); err == nil {
		t.Fatal("flat comment without revisions silently became a PR")
	}
}

func TestAACRMixedExportWithCoordinateMetadata(t *testing.T) {
	rows := []string{
		`{"id":"range","local_repo":"example","base":"main","head":"feature","from_line":null,"to_line":null}`,
		`{"id":"patch","patch":"diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n","from_line":1,"to_line":2,"pr_source_commit":null}`,
		flatComment,
	}
	p := filepath.Join(t.TempDir(), "mixed.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(rows, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := LoadAACRSamples(p)
	if err != nil || len(all) != 3 || all[0].flat || all[1].flat || !all[2].flat {
		t.Fatalf("mixed export: %d records, %v", len(all), err)
	}
	for _, row := range all {
		if _, err := row.ToCase(""); err != nil {
			t.Fatal(err)
		}
	}
	for _, extra := range []string{`"base":"main","head":"feature"`, `"patch":"some diff"`, `"comments":[{"path":"file","line":1}]`} {
		both := strings.Replace(flatComment, "{", "{"+extra+",", 1)
		if err := json.Unmarshal([]byte(both), &AACRSample{}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("silently chose a format for %s: %v", extra, err)
		}
	}
}

func TestAACRMixedRecordsAndCommitCase(t *testing.T) {
	// Unrelated metadata must not be decoded using the other format's types.
	upper := strings.NewReplacer(strings.Repeat("a", 40), strings.Repeat("A", 40), strings.Repeat("b", 40), strings.Repeat("B", 40), "lib.go", "other.go").Replace(flatComment)
	extra := strings.Replace(upper, "{", `{"id":42,"author":{"login":"user"},"repo":{ "name":"example" },`, 1)
	legacy := `{"id":"old","local_repo":"repo","base":"Release","head":"Feature","comments":[{"path":"x.go","line":1}],"pr_source_commit":null}`
	path := filepath.Join(t.TempDir(), "mixed.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join([]string{flatComment, legacy, extra}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := LoadAACRSamples(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || len(samples[0].Comments) != 2 || samples[0].Comments[1].Path != "other.go" || samples[1].Base != "Release" || samples[1].Head != "Feature" {
		t.Fatalf("wrong grouped samples: %+v", samples)
	}
	var row AACRSample
	if err := json.Unmarshal([]byte(upper), &row); err != nil || row.Base != samples[0].Base || row.Head != samples[0].Head {
		t.Fatalf("case-dependent flat IDs: %+v, %v", row, err)
	}
}

func TestAACRLocalRepoRelativeToCWDOrRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	root := "repos"
	legacy := filepath.Join(root, "owner", "repo")
	doubled := filepath.Join(root, legacy)
	for _, repo := range []string{legacy, doubled, "outside"} {
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for local, want := range map[string]string{
		legacy:                         legacy,
		filepath.Join("owner", "repo"): legacy,
		"outside":                      filepath.Join(root, "outside"),
	} {
		got := resolveAACRRepoPath(AACRSample{LocalRepo: local}, root)
		if filepath.Clean(got) != want {
			t.Errorf("local_repo %q resolved to %q, want %q", local, got, want)
		}
	}
}

func TestAACRRootDiagnostics(t *testing.T) {
	root := t.TempDir()
	for _, local := range []string{"../outside", t.TempDir()} {
		for _, patch := range []string{"", "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"} {
			s := AACRSample{ID: "invalid", LocalRepo: local, Base: "HEAD^", Head: "HEAD", Patch: patch}
			if _, err := s.ToCase(root); err == nil || !strings.Contains(err.Error(), "outside --repo-root") {
				t.Fatalf("lost repository restriction for %q: %v", local, err)
			}
		}
	}
}

func checkPatchBoundaryWithoutRange(t *testing.T, root, local, want string) {
	t.Helper()
	for _, refs := range [][2]string{{}, {"HEAD", ""}, {"", "HEAD"}} {
		s := AACRSample{ID: "boundary", LocalRepo: local, Base: refs[0], Head: refs[1],
			Patch: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"}
		r, err := runAACRSample(t.Context(), s, root, "fake", t.TempDir(), review.Options{
			Model: "fake", Client: fixtureModel{err: errors.New("unexpected dispatch")},
		}, store.LogSettings{})
		if err == nil || !strings.Contains(err.Error(), want) || r.InputKind != "" || len(r.Agents) != 0 {
			t.Errorf("refs %q: patch bypassed %s, got %v", refs, want, err)
		}
	}
}

func TestAACRRootCanBeALink(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	parent := t.TempDir()
	physical := filepath.Join(parent, "physical")
	repo := filepath.Join(physical, "checkout")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	links := filepath.Join(parent, "links")
	if err := os.Mkdir(links, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(links, "link")
	if runtime.GOOS == "windows" {
		cmd := exec.CommandContext(t.Context(), "cmd", "/d", "/c", "mklink", "/J", "link", filepath.Join("..", "physical"))
		cmd.Dir = links
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create junction: %v: %s", err, out)
		}
	} else if err := os.Symlink(physical, root); err != nil {
		t.Skipf("cannot create directory link: %v", err)
	}
	s := AACRSample{ID: "linked-root", LocalRepo: repo, Base: "HEAD^", Head: "HEAD"}
	c, err := s.ToCase(root)
	if err != nil || c.Repo != repo || checkSnapshotPath(root, c.Repo) != nil {
		t.Fatalf("physical checkout rejected under linked root: %q, %v", c.Repo, err)
	}
	// The same link is an escape when only its parent is authorized.
	_, cleanup, err := localSnapshot(t.Context(), filepath.Join(root, "checkout"), links, &c)
	if cleanup != nil {
		cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "outside --repo-root") {
		t.Fatalf("checkout via external directory link: %v", err)
	}
	checkPatchBoundaryWithoutRange(t, links, filepath.Join("link", "checkout"), "outside --repo-root")
}

func TestAACRInlinePatchWithoutGitRange(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	root := t.TempDir()
	if err := git(t.Context(), root, "init", "--quiet", "--template=", "local"); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"", "missing", "local"} {
		s := AACRSample{ID: "inline", LocalRepo: repo,
			Patch: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new\n"}
		r, err := runAACRSample(t.Context(), s, root, "fake", t.TempDir(), review.Options{
			Model: "fake", Plan: "survey", Client: fixtureModel{text: `{"findings":[]}`},
		}, store.LogSettings{})
		if err != nil || r.InputKind != patchInput || (r.SnapshotWarning != "") != (repo == "missing") {
			t.Errorf("repo %q: kind=%q warning=%q err=%v", repo, r.InputKind, r.SnapshotWarning, err)
		}
	}
}

func TestLocalCommitDistinguishesExitStatus(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "no-config"))
	t.Setenv("LC_ALL", "C")
	_, err := localCommit(t.Context(), dir, "HEAD")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 128 || errors.Is(err, errSnapshotUnavailable) || !strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("fatal Git error must not allow a fallback: %v", err)
	}
	if err := git(t.Context(), dir, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	_, err = localCommit(t.Context(), dir, "missing")
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !errors.Is(err, errSnapshotUnavailable) {
		t.Fatalf("missing revision should allow a fallback: %v", err)
	}
}

func TestAACRRootRejectsSharedObjectDatabase(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	ctx := t.Context()
	src, root := t.TempDir(), t.TempDir()
	if err := git(ctx, src, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	if err := git(ctx, src, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := git(ctx, root, "clone", "--shared", "--no-checkout", "--template=", src, "local"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "local")
	check := func() {
		t.Helper()
		c := Case{Base: "HEAD", Head: "HEAD"}
		_, cleanup, err := localSnapshot(ctx, dir, root, &c)
		if cleanup != nil {
			cleanup()
		}
		if err == nil || !strings.Contains(err.Error(), "alternates") {
			t.Errorf("shared object store should be refused before resolving revisions: %v", err)
		}
	}
	check()
	checkPatchBoundaryWithoutRange(t, root, "local", "alternates")
	// A relative alternate is interpreted from the source object directory.
	objects := filepath.Join(dir, ".git", "objects")
	relative, err := filepath.Rel(objects, filepath.Join(src, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objects, "info", "alternates"), []byte(filepath.ToSlash(relative)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestAACRRootChecksPerWorktreeGitDirectory(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	ctx := t.Context()
	root := t.TempDir()
	if err := git(ctx, root, "init", "--quiet", "--template="); err != nil {
		t.Fatal(err)
	}
	if err := git(ctx, root, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	// The linked checkout and common Git directory are under the root,
	// but its per-worktree Git directory lives elsewhere.
	linked, admin := filepath.Join(root, "linked"), t.TempDir()
	if err := os.Mkdir(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for p, v := range map[string]string{
		filepath.Join(linked, ".git"):     "gitdir: " + filepath.ToSlash(admin),
		filepath.Join(admin, "HEAD"):      head,
		filepath.Join(admin, "commondir"): filepath.ToSlash(filepath.Join(root, ".git")),
		filepath.Join(admin, "gitdir"):    filepath.ToSlash(filepath.Join(linked, ".git")),
	} {
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := Case{Base: "HEAD", Head: "HEAD"}
	_, cleanup, err := localSnapshot(ctx, linked, root, &c)
	if cleanup != nil {
		cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "outside --repo-root") {
		t.Fatalf("external worktree metadata not rejected: %v", err)
	}
	checkPatchBoundaryWithoutRange(t, root, "linked", "outside --repo-root")
}
