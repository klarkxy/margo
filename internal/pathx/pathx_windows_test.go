//go:build windows

package pathx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelWithinWindowsJunctionAndDriveCasing(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	nested := filepath.Join(base, "Pkg", "SubDir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "App.go"), []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Differing drive/directory casing still matches and preserves suffix casing.
	upperBase := strings.ToUpper(base)
	lowerBase := strings.ToLower(base)
	wantExisting := filepath.Join("Pkg", "SubDir", "App.go")
	if rel, ok := RelWithin(upperBase, filepath.Join(lowerBase, "Pkg", "SubDir", "App.go")); !ok || rel != wantExisting {
		t.Fatalf("RelWithin(upperBase, lower target) = (%q, %v), want (%q, true)", rel, ok, wantExisting)
	}
	wantMissing := filepath.Join("Pkg", "SubDir", "DeletedFile.Go")
	if rel, ok := RelWithin(upperBase, filepath.Join(lowerBase, "Pkg", "SubDir", "DeletedFile.Go")); !ok || rel != wantMissing {
		t.Fatalf("RelWithin(upperBase, missing lower target) = (%q, %v), want (%q, true)", rel, ok, wantMissing)
	}

	// Windows directory junction into base and escaping outside base.
	junctionToBase := filepath.Join(t.TempDir(), "base-junction")
	makeDirLink(t, base, junctionToBase)
	if rel, ok := RelWithin(upperBase, filepath.Join(junctionToBase, "Pkg", "SubDir", "DeletedFile.Go")); !ok || rel != wantMissing {
		t.Fatalf("RelWithin(junction missing) = (%q, %v), want (%q, true)", rel, ok, wantMissing)
	}

	escapeJunction := filepath.Join(base, "escape-junction")
	makeDirLink(t, outside, escapeJunction)
	if IsWithin(base, escapeJunction) || IsWithin(base, filepath.Join(escapeJunction, "child")) {
		t.Fatal("IsWithin allowed target through escaping junction")
	}

	// Cross-drive paths are rejected.
	otherDrive := `Z:\other\repo\file.go`
	if strings.EqualFold(filepath.VolumeName(base), "Z:") {
		otherDrive = `Y:\other\repo\file.go`
	}
	if _, ok := relWithinCanonical(base, otherDrive, true); ok {
		t.Fatalf("relWithinCanonical allowed cross-drive target %q under %q", otherDrive, base)
	}
}
