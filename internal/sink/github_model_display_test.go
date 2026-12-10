package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubRenderModelDisplayDoubleSlashSelection(t *testing.T) {
	d := store.Draft{
		HeadSHA: "abcdef1234567890",
		Model:   "//klarkxy/deepseek-v4.1-flash",
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if !strings.Contains(body, "(klarkxy/deepseek-v4.1-flash)") {
		t.Fatalf("expected canonical model ID without leading slash, got body:\n%s", body)
	}
}
