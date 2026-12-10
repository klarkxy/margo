package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubReviewPreservesSlashInsideModelID(t *testing.T) {
	d := store.Draft{
		HeadSHA: "abcdef1234567890",
		Model:   "magpie/klarkxy/deepseek-v4.1-flash",
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if !strings.Contains(body, "(klarkxy/deepseek-v4.1-flash)") {
		t.Fatalf("expected model header to preserve vendor/model ID, got:\n%s", body)
	}
}
