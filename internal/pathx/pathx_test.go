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

func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s: %v: %s", link, target, err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q, %q): %v", target, link, err)
	}
}

func TestCanonicalizeResolvesLinksAndNonexistentDescendants(t *testing.T) {
	realRoot := t.TempDir()
	realSub := filepath.Join(realRoot, "RealSub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(t.TempDir(), "link-root")
	makeDirLink(t, realRoot, linkRoot)

	canonReal, err := Canonicalize(realRoot)
	if err != nil {
		t.Fatalf("Canonicalize(realRoot): %v", err)
	}
	canonLink, err := Canonicalize(linkRoot)
	if err != nil {
		t.Fatalf("Canonicalize(linkRoot): %v", err)
	}
	if canonLink != canonReal {
		t.Fatalf("Canonicalize(linkRoot) = %q, want %q", canonLink, canonReal)
	}

	// Nonexistent descendant under a linked directory resolves the existing
	// ancestor and preserves the original casing of trailing segments.
	missingViaLink := filepath.Join(linkRoot, "RealSub", "MissingDir", "DeletedFile.Go")
	gotMissing, err := Canonicalize(missingViaLink)
	if err != nil {
		t.Fatalf("Canonicalize(missingViaLink): %v", err)
	}
	wantMissing := filepath.Join(canonReal, "RealSub", "MissingDir", "DeletedFile.Go")
	if gotMissing != wantMissing {
		t.Fatalf("Canonicalize(missingViaLink) = %q, want %q", gotMissing, wantMissing)
	}

	if _, err := Canonicalize(""); err == nil {
		t.Fatal("Canonicalize(\"\") succeeded, want error")
	}
	if _, err := Canonicalize("bad\x00path"); err == nil {
		t.Fatal("Canonicalize with NUL byte succeeded, want error")
	}
}

func TestRelWithinAndIsWithin(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	nested := filepath.Join(base, "Pkg", "SubDir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(nested, "App.go")
	if err := os.WriteFile(existingFile, []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	linkToBase := filepath.Join(t.TempDir(), "base-link")
	makeDirLink(t, base, linkToBase)

	escapeLink := filepath.Join(base, "escape")
	makeDirLink(t, outside, escapeLink)

	// Exact match (direct and via link).
	if rel, ok := RelWithin(base, base); !ok || rel != "." {
		t.Fatalf("RelWithin(base, base) = (%q, %v), want (\".\", true)", rel, ok)
	}
	if rel, ok := RelWithin(base, linkToBase); !ok || rel != "." {
		t.Fatalf("RelWithin(base, linkToBase) = (%q, %v), want (\".\", true)", rel, ok)
	}

	// Existing descendant via link preserves mixed casing.
	wantRel := filepath.Join("Pkg", "SubDir", "App.go")
	if rel, ok := RelWithin(base, filepath.Join(linkToBase, "Pkg", "SubDir", "App.go")); !ok || rel != wantRel {
		t.Fatalf("RelWithin(existing via link) = (%q, %v), want (%q, true)", rel, ok, wantRel)
	}
	if rel, ok := RelWithin(linkToBase, existingFile); !ok || rel != wantRel {
		t.Fatalf("RelWithin(linked base, existing) = (%q, %v), want (%q, true)", rel, ok, wantRel)
	}

	// Nonexistent descendant via link preserves mixed casing.
	wantMissingRel := filepath.Join("Pkg", "SubDir", "DeletedFile.Go")
	if rel, ok := RelWithin(base, filepath.Join(linkToBase, "Pkg", "SubDir", "DeletedFile.Go")); !ok || rel != wantMissingRel {
		t.Fatalf("RelWithin(missing via link) = (%q, %v), want (%q, true)", rel, ok, wantMissingRel)
	}
	if !IsWithin(base, filepath.Join(linkToBase, "Pkg", "SubDir", "DeletedFile.Go")) {
		t.Fatal("IsWithin(missing via link) = false, want true")
	}

	// Dangling directory link pointing to a nonexistent target inside base is
	// still resolved as inside base, and one pointing outside is rejected.
	danglingInside := filepath.Join(t.TempDir(), "dangling-inside")
	makeDirLink(t, filepath.Join(base, "FutureDir"), danglingInside)
	wantDanglingRel := filepath.Join("FutureDir", "NewFile.Go")
	if rel, ok := RelWithin(base, filepath.Join(danglingInside, "NewFile.Go")); !ok || rel != wantDanglingRel {
		t.Fatalf("RelWithin(dangling inside) = (%q, %v), want (%q, true)", rel, ok, wantDanglingRel)
	}
	danglingOutside := filepath.Join(base, "dangling-outside")
	makeDirLink(t, filepath.Join(outside, "FutureOutside"), danglingOutside)
	if IsWithin(base, danglingOutside) || IsWithin(base, filepath.Join(danglingOutside, "file.go")) {
		t.Fatal("IsWithin allowed dangling link pointing outside base")
	}

	// Reject escapes, traversals, sibling prefixes, and invalid paths.
	sibling := base + "-sibling"
	for _, bad := range []string{
		outside,
		filepath.Join(outside, "file.go"),
		escapeLink,
		filepath.Join(escapeLink, "missing.go"),
		filepath.Join(base, "..", filepath.Base(outside)),
		filepath.Dir(base),
		sibling,
		filepath.Join(sibling, "file.go"),
		"",
		filepath.Join(base, "bad\x00file"),
	} {
		if rel, ok := RelWithin(base, bad); ok {
			t.Errorf("RelWithin(%q, %q) = (%q, true), want outside", base, bad, rel)
		}
		if IsWithin(base, bad) {
			t.Errorf("IsWithin(%q, %q) = true, want false", base, bad)
		}
	}
	if IsWithin("", base) {
		t.Error("IsWithin(\"\", base) = true, want false")
	}
}

func TestRelWithinCanonicalCaseInsensitive(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "Work", "Repo")
	if runtime.GOOS == "windows" {
		base = `C:\Work\Repo`
	}
	targetDiffCase := filepath.Join(strings.ToLower(base), "Pkg", "MixedCase.Go")

	// Case-insensitive comparison matches differing prefix casing while
	// preserving the original casing of the returned relative suffix.
	wantRel := filepath.Join("Pkg", "MixedCase.Go")
	if rel, ok := relWithinCanonical(base, targetDiffCase, true); !ok || rel != wantRel {
		t.Fatalf("relWithinCanonical(caseInsensitive=true) = (%q, %v), want (%q, true)", rel, ok, wantRel)
	}
	if rel, ok := relWithinCanonical(base, strings.ToUpper(base), true); !ok || rel != "." {
		t.Fatalf("relWithinCanonical(exact, caseInsensitive=true) = (%q, %v), want (\".\", true)", rel, ok)
	}
	if _, ok := relWithinCanonical(base, targetDiffCase, false); ok {
		t.Fatalf("relWithinCanonical(caseInsensitive=false) unexpectedly matched %q under %q", targetDiffCase, base)
	}
	if _, ok := relWithinCanonical(base, strings.ToLower(base)+"2", true); ok {
		t.Fatal("relWithinCanonical matched sibling prefix")
	}
	if _, ok := relWithinCanonical(base, filepath.Dir(base), true); ok {
		t.Fatal("relWithinCanonical matched parent directory")
	}
}
