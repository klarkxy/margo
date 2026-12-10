package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSecureJoinRejectsDanglingSymlinkOutsideRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside", "future.txt")
	link := filepath.Join(repo, "dangling.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	root, err := fileRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: root}
	_, err = env.secureJoin(root, "dangling.txt")
	if err == nil {
		t.Fatalf("expected dangling symlink escaping repo to be rejected")
	}
	if !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected escape policy error, got: %v", err)
	}
}

func TestSecureJoinRejectsChainedParentSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	ab := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(ab, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant a decoy file at repo/a/b/outside.txt to catch lexical up/.. folding.
	if err := os.WriteFile(filepath.Join(ab, "outside.txt"), []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".."), filepath.Join(ab, "up")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "outside.txt"), filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strings.Join([]string{"a", "b", "up", "..", "outside.txt"}, string(filepath.Separator)), filepath.Join(repo, "trick")); err != nil {
		t.Fatal(err)
	}

	root, err := fileRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: root}

	for _, rel := range []string{"a/b/up/escape", "trick"} {
		got, err := env.secureJoin(root, rel)
		if err == nil {
			t.Fatalf("expected %q to be rejected as escaping repo, got %q", rel, got)
		}
		if !strings.Contains(err.Error(), "escapes") {
			t.Fatalf("expected escape policy error for %q, got: %v", rel, err)
		}
	}
}

func TestSecureJoinAllowsInRepoDanglingSymlinkThroughDirSymlink(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	ab := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(ab, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("a", "b"), filepath.Join(repo, "link_dir")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "missing.txt"), filepath.Join(ab, "dangling")); err != nil {
		t.Fatal(err)
	}

	root, err := fileRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: root}
	got, err := env.secureJoin(root, "link_dir/dangling")
	if err != nil {
		t.Fatalf("expected in-repo dangling symlink to be allowed, got: %v", err)
	}
	want := filepath.Join(root, "missing.txt")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAnchorUnresolvedPathDriveRelativeRoot(t *testing.T) {
	winVol := func(p string) string {
		if len(p) >= 2 && p[1] == ':' {
			return p[:2]
		}
		return ""
	}

	base, segs := anchorUnresolvedPath(`C:\repo\sub`, `\outside\future.txt`, '\\', winVol)
	if base != `C:\` {
		t.Fatalf("base = %q, want %q", base, `C:\`)
	}
	wantSegs := []string{"outside", "future.txt"}
	if !reflect.DeepEqual(segs, wantSegs) {
		t.Fatalf("segs = %v, want %v", segs, wantSegs)
	}

	base, segs = anchorUnresolvedPath(`C:\repo\sub`, `D:\other\file.txt`, '\\', winVol)
	if base != `D:\` || !reflect.DeepEqual(segs, []string{"other", "file.txt"}) {
		t.Fatalf("cross-drive anchor got base=%q segs=%v", base, segs)
	}

	base, segs = anchorUnresolvedPath(`C:\repo\sub`, `..\sibling\file.txt`, '\\', winVol)
	if base != `C:\repo\sub` || !reflect.DeepEqual(segs, []string{"..", "sibling", "file.txt"}) {
		t.Fatalf("relative anchor got base=%q segs=%v", base, segs)
	}
}

func TestSecureJoinSanitizesResolveErrorHostPath(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(repo, "loop_a")
	b := filepath.Join(repo, "loop_b")
	if err := os.Symlink(b, a); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	root, err := fileRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	env := Env{RepoDir: root}
	_, err = env.secureJoin(root, "loop_a")
	if err == nil {
		t.Fatalf("expected symlink loop error")
	}
	if strings.Contains(err.Error(), root) {
		t.Fatalf("expected host repo path to be sanitized, got: %v", err)
	}
}
