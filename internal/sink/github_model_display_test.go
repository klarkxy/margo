package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubRenderOmitsModelAndMargoAttribution(t *testing.T) {
	d := store.Draft{
		HeadSHA: "abcdef1234567890",
		Model:   "//klarkxy/deepseek-v4.1-flash",
		Effort:  "high",
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	for _, forbidden := range []string{"Reviewer:", "Margo", "deepseek-v4.1-flash", "klarkxy", "effort"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("GitHubReview must not expose %q, got body:\n%s", forbidden, body)
		}
	}
}
