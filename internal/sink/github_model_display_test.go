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
	if !strings.Contains(body, "Reviewer: [Margo](https://github.com/klarkxy/margo) (deepseek-v4.1-flash) @ `abcdef1`") {
		t.Fatalf("expected public model name without a vendor prefix, got body:\n%s", body)
	}
	if strings.Contains(body, "//klarkxy") {
		t.Fatalf("GitHubReview must not expose vendor routing prefix, got body:\n%s", body)
	}
}
