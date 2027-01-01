//go:build windows

package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/source"
)

func TestNormalizeEvidencePathForInputWindowsDriveCasing(t *testing.T) {
	repo := t.TempDir()
	pkgDir := filepath.Join(repo, "Pkg", "SubDir")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "App.go"), []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	input := &source.ReviewInput{RepoDir: strings.ToUpper(repo)}
	lowerRoot := strings.ToLower(repo)

	if got := normalizeEvidencePathForInput(filepath.Join(lowerRoot, "Pkg", "SubDir", "App.go"), input); got != "Pkg/SubDir/App.go" {
		t.Fatalf("existing with differing drive casing = %q, want %q", got, "Pkg/SubDir/App.go")
	}
	if got := normalizeEvidencePathForInput(filepath.Join(lowerRoot, "Pkg", "SubDir", "DeletedFile.Go"), input); got != "Pkg/SubDir/DeletedFile.Go" {
		t.Fatalf("deleted with differing drive casing = %q, want %q", got, "Pkg/SubDir/DeletedFile.Go")
	}
}
