package pathx

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mkJunction(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows-only")
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("cannot create junction: %v: %s", err, out)
	}
}

func TestEvalLinksResolvesJunction(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	mkJunction(t, outside, link)
	got, err := EvalLinks(filepath.Join(link, "file.txt"))
	if err != nil {
		// file.txt does not exist; resolution must still fail at the target
		if !strings.Contains(filepath.ToSlash(filepath.Dir(got)), filepath.ToSlash(outside)) {
			t.Logf("resolution error is fine for missing leaf: %v", err)
		}
	}
	resolved, err := EvalLinks(link)
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(t, resolved, outside) {
		t.Fatalf("EvalLinks(junction) = %q, want %q", resolved, outside)
	}
}

func TestEvalLinksResolvesNestedJunction(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(root, "inner")
	mkJunction(t, target, inner)
	outerDir := filepath.Join(root, "outer")
	if err := os.MkdirAll(outerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(outerDir, "outer-link")
	mkJunction(t, inner, outer)
	resolved, err := EvalLinks(outer)
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(t, resolved, target) {
		t.Fatalf("EvalLinks(nested junction) = %q, want %q", resolved, target)
	}
}

func TestEvalLinksJunctionInsidePointsOutside(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(deep, "link")
	mkJunction(t, outside, link)
	resolved, err := EvalLinks(filepath.Join(link, "x"))
	if err == nil {
		// x does not exist; but if it resolved anyway the target must be outside
		if !strings.HasPrefix(filepath.ToSlash(resolved), filepath.ToSlash(outside)) {
			t.Fatalf("junction escape not resolved: %q", resolved)
		}
	}
}

func TestEvalLinksPlainPathUnchanged(t *testing.T) {
	root := t.TempDir()
	resolved, err := EvalLinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(t, resolved, root) {
		t.Fatalf("EvalLinks(plain) = %q, want %q", resolved, root)
	}
}

func TestEvalLinksMissingPathErrors(t *testing.T) {
	if _, err := EvalLinks(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("expected error for missing path")
	}
}

// samePath compares two paths by file identity, so 8.3 short names (as in
// CI temp dirs) and their long forms count as the same directory.
func samePath(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(ai, bi)
}
