package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestSummaryOnlyPublication(t *testing.T) {
	for lang, title := range map[string]string{"en": "5 review findings", "zh": "5 条审查意见", "ja": "5 件のレビュー指摘"} {
		d := foldedDraft(lang)
		d.Findings[0].Severity = finding.SeverityCritical
		d.Findings[1].Severity = ""
		verdict := Verdict(d, nil)
		d.InlineMinSeverity = store.InlineMinSeverityNone
		rec := &localizedReviewRecorder{}
		if _, err := PublishGitHubReview(t.Context(), rec, PublishOptions{Draft: d, BatchSize: 1}); err != nil {
			t.Fatal(err)
		}
		if len(rec.requests) != 1 || len(rec.requests[0].Comments) != 0 {
			t.Fatalf("wanted one body-only review: %+v", rec.requests)
		}
		body := rec.requests[0].Body
		if !strings.Contains(body, "<summary>"+title+"</summary>") || !strings.Contains(body, "Review: "+verdict) ||
			!strings.Contains(body, "x.go#L10") || !strings.Contains(DraftPreview(d, nil, nil), body) {
			t.Fatalf("unexpected summary or preview for %s: %s", lang, body)
		}
		for _, f := range d.Findings {
			if InlineFinding(d, f) || strings.Count(body, `"id":"`+f.ID+`"`) != 1 {
				t.Fatalf("expected %s once in summary: %s", f.ID, body)
			}
		}
		d.Posted = &store.PostRecord{InlineMinSeverity: d.InlineMinSeverity}
		d.InlineMinSeverity = store.InlineMinSeverityInfo
		if InlineFinding(d, d.Findings[0]) {
			t.Fatal("published summary lost its snapshot")
		}
	}
}

func TestGitHubReviewInlineMinSeverityErrorFoldsWarningAndInfo(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityError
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
		"**5 findings** (🟠 1 error · 🟡 2 warning · 🔵 2 info; 1 inline)",
		"<details><summary>Finding details (4)</summary>",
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
	if strings.Contains(body, "Finding details") {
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
	if !strings.Contains(body, "**5 findings** (🟠 1 error · 🟡 2 warning · 🔵 2 info; 3 inline)") {
		t.Fatalf("summary counts wrong:\n%s", body)
	}
	preview := DraftPreview(d, nil, nil)
	if strings.Contains(preview, "Folded into the review summary:") {
		t.Fatalf("info threshold preview lists folded findings:\n%s", preview)
	}
}

func TestGitHubReviewInlineMinSeverityTitlesPerLanguage(t *testing.T) {
	for language, want := range map[string]string{
		"zh": "<details><summary>意见详情（4）</summary>",
		"ja": "<details><summary>指摘の詳細（4）</summary>",
		"en": "<details><summary>Finding details (4)</summary>",
	} {
		d := foldedDraft(language)
		d.InlineMinSeverity = store.InlineMinSeverityError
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
	d.InlineMinSeverity = store.InlineMinSeverityWarning
	d.Posted = &store.PostRecord{} // written before the setting existed
	_, comments, _, _ := GitHubReview(d, nil, nil)
	if len(comments) != 3 {
		t.Fatalf("historical posted draft with no snapshot should keep info inline, got %d comments", len(comments))
	}
	d.Posted.InlineMinSeverity = store.InlineMinSeverityError
	_, comments, _, _ = GitHubReview(d, nil, nil)
	if len(comments) != 1 {
		t.Fatalf("posted snapshot should win over live threshold, got %d comments", len(comments))
	}
}

func TestGitHubReviewLegacyMediumSnapshotKeepsLegacyLowFoldedAndCanonicalPreview(t *testing.T) {
	d := store.Draft{
		ID:       "repo-7-abcdef1-legacy",
		Owner:    "owner",
		Repo:     "repo",
		Number:   7,
		HTMLURL:  "https://github.com/owner/repo/pull/7",
		HeadSHA:  "abcdef1234567890",
		Language: "en",
		Posted:   &store.PostRecord{InlineMinSeverity: "medium"},
		Findings: []finding.Finding{
			{ID: "fmed", Kind: finding.KindBug, Severity: finding.Severity("medium"), Path: "x.go", StartLine: 10, EndLine: 10, Title: "legacy medium", Scenario: "med scenario", Inline: true},
			{ID: "flow", Kind: finding.KindBug, Severity: finding.Severity("low"), Path: "y.go", StartLine: 20, EndLine: 20, Title: "legacy low", Scenario: "low scenario", Inline: true},
			{ID: "finv", Kind: finding.KindInvestigate, Severity: finding.Severity("high"), Path: "z.go", StartLine: 30, EndLine: 30, Title: "legacy investigate", Scenario: "inv scenario", Inline: true},
		},
	}
	body, comments, posted, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 1 || len(posted) != 2 || len(skipped) != 1 {
		t.Fatalf("comments=%d posted=%d skipped=%d", len(comments), len(posted), len(skipped))
	}
	if !strings.Contains(comments[0].Body, "legacy medium") || !strings.Contains(body, "legacy low") {
		t.Fatalf("legacy medium snapshot did not keep legacy low folded:\ncomments=%#v\nbody=%s", comments, body)
	}
	preview := DraftPreview(d, nil, nil)
	if !strings.Contains(preview, "- flow [warning] y.go:20 legacy low") {
		t.Fatalf("preview folded list did not canonicalize legacy severity:\n%s", preview)
	}
	if !strings.Contains(preview, "- finv: investigate [error] z.go:30 legacy investigate") {
		t.Fatalf("preview not-posted investigate did not canonicalize legacy severity:\n%s", preview)
	}
}

func TestSummaryOnlyPreservesEveryFindingOnOverflow(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityNone
	d.Findings[0].Scenario = strings.Repeat("文", 70000)
	ids := map[string]int64{d.Findings[0].ID: 101}
	rec := &localizedReviewRecorder{}
	if _, err := PublishGitHubReview(t.Context(), rec, PublishOptions{Draft: d, CommentIDs: ids, BodySuffix: PublishMarker("test")}); err != nil {
		t.Fatal(err)
	}
	if len(rec.requests) != 1 || len(rec.requests[0].Comments) != 0 || len(PreviouslyPosted(d, ids)) != 0 {
		t.Fatal("unexpected inline or skipped findings")
	}
	body := rec.requests[0].Body
	if len([]rune(body)) > maxGitHubReviewBodyRunes || !strings.HasSuffix(body, PublishMarker("test")) {
		t.Fatal("invalid published body")
	}
	for _, f := range d.Findings {
		if strings.Count(body, findingMetadata(f)) != 1 || !strings.Contains(body, f.Title) {
			t.Fatalf("missing %s", f.ID)
		}
	}
}
