package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubReviewInlineMinSeverityMediumFoldsLowAndInfo(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityMedium
	body, comments, posted, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 1 || len(posted) != 5 || len(skipped) != 0 {
		t.Fatalf("comments=%d posted=%d skipped=%d", len(comments), len(posted), len(skipped))
	}
	if !strings.Contains(comments[0].Body, "high bug") {
		t.Fatalf("medium finding missing from inline comments: %s", comments[0].Body)
	}
	for _, comment := range comments {
		for _, title := range []string{"low bug", "off-diff low bug", "info off-diff", "info nit"} {
			if strings.Contains(comment.Body, title) {
				t.Fatalf("folded finding %q sent as inline comment:\n%s", title, comment.Body)
			}
		}
	}
	for _, part := range []string{
		"Margo review of abcdef1: 5 findings, 1 inline comments; 0 resolved.",
		"<details><summary>4 minor findings</summary>",
		`<!-- margo {"id":"finfobody","kind":"security"} -->`,
		`<!-- margo {"id":"finfo","kind":"bug"} -->`,
		`<!-- margo {"id":"fbodylow","kind":"bug"} -->`,
		`<!-- margo {"id":"flow","kind":"bug"} -->`,
		"[`v.go:25`](https://github.com/owner/repo/blob/abcdef1234567890/v.go#L25)",
		"[`y.go:20`](https://github.com/owner/repo/blob/abcdef1234567890/y.go#L20)",
	} {
		if !strings.Contains(body, part) {
			t.Errorf("body missing %q:\n%s", part, body)
		}
	}
	if strings.Contains(body, "not attachable") {
		t.Fatalf("medium threshold left findings outside the folded block:\n%s", body)
	}
}

func TestGitHubReviewInlineMinSeverityInfoKeepsAllInline(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityInfo
	body, comments, posted, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 3 || len(posted) != 5 || len(skipped) != 0 {
		t.Fatalf("comments=%d posted=%d skipped=%d", len(comments), len(posted), len(skipped))
	}
	if strings.Contains(body, "minor findings") {
		t.Fatalf("info threshold folded findings:\n%s", body)
	}
	titles := map[string]bool{}
	for _, comment := range comments {
		for _, title := range []string{"high bug", "low bug", "info nit"} {
			if strings.Contains(comment.Body, title) {
				titles[title] = true
			}
		}
	}
	for _, title := range []string{"high bug", "low bug", "info nit"} {
		if !titles[title] {
			t.Errorf("info threshold did not keep %q inline", title)
		}
	}
	if !strings.Contains(body, "Margo review of abcdef1: 5 findings, 3 inline comments; 0 resolved.") {
		t.Fatalf("summary counts wrong:\n%s", body)
	}
	preview := DraftPreview(d, nil, nil)
	if strings.Contains(preview, "Folded into the review summary:") {
		t.Fatalf("info threshold preview lists folded findings:\n%s", preview)
	}
}

func TestGitHubReviewInlineMinSeverityTitlesPerLanguage(t *testing.T) {
	for language, want := range map[string]string{
		"zh": "<details><summary>4 条次要意见</summary>",
		"ja": "<details><summary>4 件の軽微な指摘</summary>",
		"en": "<details><summary>4 minor findings</summary>",
	} {
		d := foldedDraft(language)
		d.InlineMinSeverity = store.InlineMinSeverityMedium
		body, _, _, _ := GitHubReview(d, nil, nil)
		if !strings.Contains(body, want) {
			t.Errorf("%s body missing %q:\n%s", language, want, body)
		}
	}
}

func TestDraftPreviewMarksFoldedFindings(t *testing.T) {
	d := foldedDraft("en")
	preview := DraftPreview(d, nil, nil)
	if !strings.Contains(preview, "Folded into the review summary:\n- finfobody [info]") ||
		!strings.Contains(preview, "- finfo [info] z.go:30-31 info nit") {
		t.Fatalf("preview does not mark folded findings:\n%s", preview)
	}
	for _, scenario := range []string{"info scenario", "info off-diff scenario", "low scenario"} {
		if !strings.Contains(preview, scenario) {
			t.Errorf("preview hides finding scenario %q:\n%s", scenario, preview)
		}
	}
}

func TestGitHubReviewPostedSnapshotOverridesDraftThreshold(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityLow
	d.Posted = &store.PostRecord{} // written before the setting existed
	_, comments, _, _ := GitHubReview(d, nil, nil)
	if len(comments) != 3 {
		t.Fatalf("historical posted draft with no snapshot should keep info inline, got %d comments", len(comments))
	}
	d.Posted.InlineMinSeverity = store.InlineMinSeverityHigh
	_, comments, _, _ = GitHubReview(d, nil, nil)
	if len(comments) != 1 {
		t.Fatalf("posted snapshot should win over live threshold, got %d comments", len(comments))
	}
}
