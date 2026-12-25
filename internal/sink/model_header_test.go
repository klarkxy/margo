package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubReviewCompactAttribution(t *testing.T) {
	for _, tc := range []struct{ model, effort, want string }{
		{"remote-magpie/group/deepseek-v4.1-flash", "medium", "deepseek-v4.1-flash medium"},
		{"magpie/klarkxy/deepseek-v4.1-flash", "", "deepseek-v4.1-flash"},
		{"//vendor/model", "  ", "model"},
		{"model", "high", "model high"},
		{" remote-magpie/deepseek-v4.1-flash///  ", " medium ", "deepseek-v4.1-flash medium"},
		{"provider/ ", "", "provider"},
		{"  ", "high", "effort high"},
	} {
		d := store.Draft{HeadSHA: "6fc2327abcdef", Model: tc.model, Effort: tc.effort}
		body, _, _, _ := GitHubReview(d, nil, nil)
		want := "Reviewer: [Margo](https://github.com/klarkxy/margo) (" + tc.want + ") @ `6fc2327`"
		if got := strings.Split(body, "\n")[2]; got != want {
			t.Errorf("reviewer line for %q = %q, want %q", tc.model, got, want)
		}
	}
}
