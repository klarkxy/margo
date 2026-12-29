package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/codefs"
)

func TestSecureJoinBlocksSymlinkUnderUnicodeLowByteDir(t *testing.T) {
	base := t.TempDir()
	outsideFile := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join(base, "repo")
	// '支' is U+652F -> byte('支') == 0x2F == '/'
	subDir := filepath.Join(repoRoot, "src", "支付")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(subDir, "escape.txt")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unsupported: %v", err)
		}
		t.Fatal(err)
	}

	env := Env{RepoDir: repoRoot}
	if got, err := env.secureJoin(repoRoot, "src/支付/escape.txt"); err == nil {
		t.Fatalf("expected symlink escape to be blocked, got %q", got)
	}
}

func TestMatchGlobSegmentsNoExponentialBacktracking(t *testing.T) {
	pattern := "node_modules/**/**/**/**/**/**/**/**/**/**/**/**/nope"
	name := "node_modules/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/file.js"
	start := time.Now()
	if codefs.MatchGlobSegments(pattern, name) {
		t.Fatal("expected no match")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("codefs.MatchGlobSegments took too long (%v); backtracking guard missing", elapsed)
	}
}
