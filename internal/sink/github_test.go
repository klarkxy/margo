package sink

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func githubDraft(language string) store.Draft {
	return store.Draft{
		ID:        "repo-7-abcdef1-1",
		Owner:     "owner",
		Repo:      "repo",
		Number:    7,
		HTMLURL:   "https://github.com/owner/repo/pull/7",
		HeadSHA:   "abcdef1234567890",
		Language:  language,
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Findings: []finding.Finding{
			{
				ID:        "fmulti",
				Kind:      finding.KindBug,
				Severity:  finding.SeverityHigh,
				Path:      "x.go",
				StartLine: 10,
				EndLine:   12,
				Title:     "multi-line bug",
				Scenario:  "multi-line scenario",
				Example:   "multi-line example",
				Fix:       "multi-line fix",
				Evidence:  []finding.Ref{{Path: "x.go", StartLine: 10, EndLine: 12, Note: "multi-line evidence"}},
				Inline:    true,
			},
			{
				ID:        "fsingle",
				Kind:      finding.KindSecurity,
				Severity:  finding.SeverityLow,
				Path:      "y.go",
				StartLine: 20,
				EndLine:   20,
				Title:     "single-line security issue",
				Scenario:  "single-line scenario",
				Evidence:  []finding.Ref{{Path: "y.go", StartLine: 20, EndLine: 20, Note: "single-line evidence"}},
				Inline:    true,
			},
			{
				ID:        "fbody",
				Kind:      finding.KindBug,
				Severity:  finding.SeverityLow,
				Path:      "z.go",
				StartLine: 30,
				EndLine:   31,
				Title:     "body-only bug",
				Scenario:  "body-only scenario",
				Evidence:  []finding.Ref{{Path: "z.go", StartLine: 30, EndLine: 31, Note: "body-only evidence"}},
				Inline:    false,
			},
			{
				ID:        "finvestigate",
				Kind:      finding.KindInvestigate,
				Severity:  finding.SeverityLow,
				Path:      "x.go",
				StartLine: 40,
				EndLine:   40,
				Title:     "uncertain issue",
				Scenario:  "uncertain scenario",
				Inline:    true,
			},
			{
				ID:        "fdropped",
				Kind:      finding.KindBug,
				Severity:  finding.SeverityLow,
				Path:      "x.go",
				StartLine: 50,
				EndLine:   50,
				Title:     "dropped bug",
				Scenario:  "dropped scenario",
				Inline:    true,
			},
		},
		Excluded: []store.DraftExcluded{{Path: "go.sum", Reason: "lockfile"}},
	}
}

func TestGitHubReviewChineseLabelsAndCommentFields(t *testing.T) {
	d := githubDraft("zh")
	body, comments, posted, skipped := GitHubReview(d, map[string]bool{"fdropped": true}, nil)
	if len(posted) != 3 || len(skipped) != 2 {
		t.Fatalf("posted=%d skipped=%d", len(posted), len(skipped))
	}
	if len(comments) != 2 {
		t.Fatalf("comments=%d", len(comments))
	}
	multi := comments[0]
	if multi.Path != "x.go" || multi.Line != 12 || multi.Side != "RIGHT" || multi.StartLine != 10 || multi.StartSide != "RIGHT" {
		t.Fatalf("bad multi-line comment fields: %#v", multi)
	}
	single := comments[1]
	if single.Path != "y.go" || single.Line != 20 || single.StartLine != 0 || single.StartSide != "" {
		t.Fatalf("bad single-line comment fields: %#v", single)
	}
	for _, part := range []string{
		`<!-- margo {"id":"fmulti","kind":"bug"} -->`,
		"**[bug/high] multi-line bug**",
		"示例: multi-line example",
		"修复方向: multi-line fix",
		"<details><summary>证据</summary>",
		"- `x.go:10-12` multi-line evidence",
	} {
		if !strings.Contains(multi.Body, part) {
			t.Errorf("multi-line comment missing %q:\n%s", part, multi.Body)
		}
	}
	for _, part := range []string{
		`<!-- margo {"head":"abcdef1234567890"} -->`,
		"Margo 审查 abcdef1：3 条意见，其中 2 条为行内评论；0 条已解决。",
		"## 未能挂到改动行上的意见",
		`<!-- margo {"id":"fbody","kind":"bug"} -->`,
		"## 未审查的文件",
		"- `go.sum`: lockfile",
	} {
		if !strings.Contains(body, part) {
			t.Errorf("body missing %q:\n%s", part, body)
		}
	}
	if strings.Contains(body, "finvestigate") || strings.Contains(body, "fdropped") {
		t.Fatalf("body includes a skipped finding:\n%s", body)
	}
}

func TestGitHubReviewEnglishLabels(t *testing.T) {
	d := githubDraft("en")
	d.Excluded = nil
	body, _, _, _ := GitHubReview(d, nil, nil)
	for _, part := range []string{
		"Margo review of abcdef1: 4 findings, 3 inline comments; 0 resolved.",
		"## Findings not attachable to changed lines",
	} {
		if !strings.Contains(body, part) {
			t.Errorf("body missing %q:\n%s", part, body)
		}
	}
	if strings.Contains(body, "Files not reviewed") {
		t.Fatalf("empty exclusion list rendered:\n%s", body)
	}
	body, _, _, skipped := GitHubReview(d, map[string]bool{"fdropped": true}, nil)
	if len(skipped) != 2 {
		t.Fatalf("skipped=%d", len(skipped))
	}
	if !strings.Contains(body, "Margo review of abcdef1: 3 findings, 2 inline comments; 0 resolved.") {
		t.Fatalf("summary did not count only posted findings:\n%s", body)
	}
}

func TestDraftPreviewContainsExactBodyCommentsAndSkipped(t *testing.T) {
	d := githubDraft("zh")
	drop := map[string]bool{"fdropped": true}
	body, _, _, _ := GitHubReview(d, drop, nil)
	preview := DraftPreview(d, drop, nil)
	for _, part := range []string{
		"Target: owner/repo#7 (head abcdef1)",
		"URL: https://github.com/owner/repo/pull/7",
		"Review body:",
		"Inline comments:",
		"x.go:10-12",
		"y.go:20-20",
		"Not posted:",
		"- finvestigate: investigate",
		"- fdropped: dropped",
	} {
		if !strings.Contains(preview, part) {
			t.Errorf("preview missing %q:\n%s", part, preview)
		}
	}
	if !strings.Contains(preview, body) {
		t.Fatalf("preview does not contain the exact review body\nbody:\n%s\npreview:\n%s", body, preview)
	}
	if strings.Contains(preview, "z.go:30-31\n<!-- margo") {
		t.Fatalf("non-inline finding rendered as an inline comment:\n%s", preview)
	}
}

func TestGitHubReviewIncompleteDirectionsLabels(t *testing.T) {
	for _, tc := range []struct {
		language string
		heading  string
	}{
		{language: "zh", heading: "## 未完整审查的方向"},
		{language: "en", heading: "## Incomplete directions"},
	} {
		d := githubDraft(tc.language)
		d.IncompleteDirections = []string{"1. data flow", "2. error paths"}
		body, _, _, _ := GitHubReview(d, nil, nil)
		for _, part := range []string{tc.heading, "- 1. data flow", "- 2. error paths"} {
			if !strings.Contains(body, part) {
				t.Errorf("%s body missing %q:\n%s", tc.language, part, body)
			}
		}
	}
}

func TestResolvedSinkHelpers(t *testing.T) {
	draft := store.Draft{Language: "en", HeadSHA: "1234567890", Rechecks: []finding.Recheck{{ID: "r1", Status: finding.RecheckResolved, Title: "Fixed bug", Path: "a.go", Note: "now guarded"}}}
	body, comments, _, _ := GitHubReview(draft, nil, nil)
	if len(comments) != 0 || !strings.Contains(body, "## Resolved") || !strings.Contains(body, "Fixed bug") || !strings.Contains(body, "1 resolved") {
		t.Fatalf("body %q comments %#v", body, comments)
	}
	body, _, _, _ = GitHubReview(draft, nil, map[string]int64{"r1": 42})
	if strings.Contains(body, "## Resolved") {
		t.Fatal("thread reply duplicated in body")
	}
	id, ok := ParseFindingMetadata("<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->\nbody")
	if !ok || id != "f1" {
		t.Fatalf("metadata %q %v", id, ok)
	}
	reply := ResolvedReply("en", "f1", "1234567890", "note")
	if !strings.HasPrefix(reply, "<!-- margo {\"resolved\":\"f1\"} -->") || !strings.Contains(reply, "1234567") || !strings.Contains(reply, "note") {
		t.Fatalf("reply %q", reply)
	}
}

func TestIsResolvedReply(t *testing.T) {
	if !IsResolvedReply(ResolvedReply("en", "f1", "1234567890", "note")) {
		t.Fatal("resolved reply not recognized")
	}
	if IsResolvedReply(`<!-- margo human note
looks machine-ish`) {
		t.Fatal("human prefix treated as resolved reply")
	}
	if IsResolvedReply(`<!-- margo {"id":"f1"} -->
finding`) {
		t.Fatal("finding metadata treated as resolved reply")
	}
}
