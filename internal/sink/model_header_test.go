package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubReviewOmitsReviewerAttributionHeader(t *testing.T) {
	for _, tc := range []struct{ model, effort string }{
		{"remote-magpie/group/deepseek-v4.1-flash", "medium"},
		{"magpie/klarkxy/deepseek-v4.1-flash", ""},
		{"//vendor/model", "  "},
		{"model", "high"},
	} {
		d := store.Draft{HeadSHA: "6fc2327abcdef", Model: tc.model, Effort: tc.effort}
		body, _, _, _ := GitHubReview(d, nil, nil)
		for _, forbidden := range []string{"Reviewer:", "Margo", "https://github.com/klarkxy/margo", "deepseek-v4.1-flash"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("GitHubReview for %q leaked %q:\n%s", tc.model, forbidden, body)
			}
		}
	}
}
