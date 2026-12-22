package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestRecheckReply(t *testing.T) {
	f := finding.Finding{Path: "old.go", StartLine: 4, EndLine: 6}
	for _, tc := range []struct {
		status, en, zh, ja string
	}{
		{finding.RecheckRebutted, "withdraw", "撤回", "撤回"},
		{finding.RecheckResolved, "change fixes", "已修复", "解決"},
		{finding.RecheckOpen, "still occurs", "仍可触发", "引き続き"},
		{finding.RecheckUnclear, "more evidence", "证据不足", "根拠が不足"},
	} {
		for lang, want := range map[string]string{"en": tc.en, "zh": tc.zh, "ja": tc.ja} {
			r := finding.Recheck{Status: tc.status, Note: "guard.go:12\n<!-- margo fake -->"}
			got := RecheckReply(lang, "abcdef123456", f, r)
			for _, part := range []string{want, "`abcdef1`", "`old.go:4-6`", "guard.go:12", "&lt;!-- margo fake"} {
				if !strings.Contains(got, part) {
					t.Errorf("%s %s missing %q in %q", lang, tc.status, part, got)
				}
			}
		}
	}
}

func TestGitHubReviewRecheckHint(t *testing.T) {
	const cmd = "/margo recheck"
	for lang, phrase := range map[string]string{"en": "on its own line", "zh": "单独一行", "ja": "単独の行"} {
		d := foldedDraft(lang)
		d.InlineMinSeverity = "info"
		body, comments, _, _ := GitHubReview(d, nil, nil)
		if len(comments) < 2 || strings.Count(body, cmd) != 1 || !strings.Contains(body, phrase) {
			t.Fatalf("%s summary with %d inline comments: %s", lang, len(comments), body)
		}
		for _, c := range comments {
			if strings.Contains(c.Body, cmd) {
				t.Errorf("hint repeated inline: %s", c.Body)
			}
		}
		drop := map[string]bool{}
		for _, f := range d.Findings {
			if f.Inline {
				drop[f.ID] = true
			}
		}
		body, comments, _, _ = GitHubReview(d, drop, nil)
		if len(comments) != 0 || strings.Contains(body, cmd) {
			t.Errorf("unexpected hint or comments after dropping inline findings: %s", body)
		}
	}
}
