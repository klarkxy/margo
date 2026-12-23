package sink

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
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
				Severity:  finding.SeverityError,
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
				Severity:  finding.SeverityWarning,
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
				Severity:  finding.SeverityWarning,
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
				Severity:  finding.SeverityWarning,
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
				Severity:  finding.SeverityWarning,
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

func TestPostedReviewDefaultsToPublishedDrops(t *testing.T) {
	d := githubDraft("en")
	d.Posted = &store.PostRecord{Dropped: []string{"fmulti"}, Verdict: VerdictApproved}
	body, comments, _, skipped := GitHubReview(d, nil, nil)
	if !strings.Contains(body, "\nReview: approved\n") || len(comments) != 2 || len(skipped) != 2 {
		t.Fatalf("unexpected review: %s\ncomments: %v\nskipped: %v", body, comments, skipped)
	}
	preview := DraftPreview(d, map[string]bool{}, nil)
	if !strings.Contains(preview, "- fmulti: dropped") || strings.Contains(preview, `<!-- margo {"id":"fmulti",`) {
		t.Fatalf("preview did not honor published drops:\n%s", preview)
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
		"🟠 [error] **multi-line bug**",
		"**示例**: multi-line example",
		"**修复方向**: multi-line fix",
		"<details><summary>证据</summary>",
		"- [`x.go:10-12`](https://github.com/owner/repo/blob/abcdef1234567890/x.go#L10-L12) multi-line evidence",
	} {
		if !strings.Contains(multi.Body, part) {
			t.Errorf("multi-line comment missing %q:\n%s", part, multi.Body)
		}
	}
	if !strings.Contains(single.Body, "- [`y.go:20`](https://github.com/owner/repo/blob/abcdef1234567890/y.go#L20) single-line evidence") {
		t.Errorf("single-line comment missing exact evidence link:\n%s", single.Body)
	}
	if strings.Contains(multi.Body, "\n\n`x.go:10-12`\n\n") || strings.Contains(multi.Body, "\n\n[`x.go:10-12`](") {
		t.Errorf("inline comment repeats its location:\n%s", multi.Body)
	}
	for _, part := range []string{
		`<!-- margo {"head":"abcdef1234567890"} -->`,
		"**3 条意见**（🟠 1 error · 🟡 2 warning；2 条行内）",
		"## 未能挂到改动行上的意见",
		`<!-- margo {"id":"fbody","kind":"bug"} -->`,
		"🟡 [warning] **body-only bug**\n\n[`z.go:30-31`](https://github.com/owner/repo/blob/abcdef1234567890/z.go#L30-L31)\n\nbody-only scenario",
		"- [`z.go:30-31`](https://github.com/owner/repo/blob/abcdef1234567890/z.go#L30-L31) body-only evidence",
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
		"**4 findings** (🟠 1 error · 🟡 3 warning; 3 inline)",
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
	if !strings.Contains(body, "**3 findings** (🟠 1 error · 🟡 2 warning; 2 inline)") {
		t.Fatalf("summary did not count only posted findings:\n%s", body)
	}
}

func TestRenderGitHubFindingSeverityLabels(t *testing.T) {
	labels := labelsFor("en")
	tests := []struct {
		name     string
		severity finding.Severity
		kind     finding.Kind
		want     string
	}{
		{name: "critical", severity: finding.SeverityCritical, kind: finding.KindBug, want: "🔴 [critical] **title**"},
		{name: "error", severity: finding.SeverityError, kind: finding.KindBug, want: "🟠 [error] **title**"},
		{name: "warning", severity: finding.SeverityWarning, kind: finding.KindBug, want: "🟡 [warning] **title**"},
		{name: "info", severity: finding.SeverityInfo, kind: finding.KindBug, want: "🔵 [info] **title**"},
		{name: "legacy high", severity: finding.Severity("high"), kind: finding.KindBug, want: "🟠 [error] **title**"},
		{name: "legacy medium", severity: finding.Severity("medium"), kind: finding.KindBug, want: "🟡 [warning] **title**"},
		{name: "empty", severity: "", kind: finding.KindBug, want: "**title**"},
		{name: "security suffix", severity: finding.SeverityWarning, kind: finding.KindSecurity, want: "🟡 [warning] **title** · security"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rendered := renderGitHubFinding(finding.Finding{ID: "f1", Kind: tc.kind, Severity: tc.severity, Title: "title", Scenario: "scenario"}, labels, "")
			lines := strings.Split(rendered, "\n")
			if len(lines) < 2 || lines[1] != tc.want {
				t.Fatalf("title line %q want %q:\n%s", lines[1], tc.want, rendered)
			}
		})
	}
}

func TestGitHubReviewEvidenceLocation(t *testing.T) {
	tests := []struct {
		name   string
		change func(*store.Draft)
		want   string
	}{
		{"missing owner", func(d *store.Draft) { d.Owner = "" }, "`y.go:20`"},
		{"missing repo", func(d *store.Draft) { d.Repo = "" }, "`y.go:20`"},
		{"missing head", func(d *store.Draft) { d.HeadSHA = "" }, "`y.go:20`"},
		{"missing path", func(d *store.Draft) { d.Findings[1].Evidence[0].Path = "" }, "`L20`"},
		{"escaped path", func(d *store.Draft) { d.Findings[1].Evidence[0].Path = "src/a `(b)#%.go" },
			"[`` src/a `(b)#%.go:20 ``](https://github.com/owner/repo/blob/abcdef1234567890/src/a%20%60%28b%29%23%25.go#L20)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := githubDraft("en")
			tc.change(&d)
			_, comments, _, _ := GitHubReview(d, map[string]bool{"fdropped": true}, nil)
			if want := "- " + tc.want + " single-line evidence\n"; !strings.Contains(comments[1].Body, want) {
				t.Errorf("evidence missing %q:\n%s", want, comments[1].Body)
			}
		})
	}
}

func TestGitHubLocationLinkNormalizesPath(t *testing.T) {
	const blobBase = "https://github.com/owner/repo/blob/abcdef1234567890/"
	tests := []struct {
		name     string
		path     string
		wantPath string
	}{
		{name: "leading slash", path: "/src/file.go", wantPath: "src/file.go"},
		{name: "doubled slash", path: "src//file.go", wantPath: "src/file.go"},
		{name: "backslash", path: `\src\file.go`, wantPath: "src/file.go"},
		{name: "parent inside repo", path: "src/tmp/../file.go", wantPath: "src/file.go"},
		{name: "only slashes", path: "///"},
		{name: "current directory", path: "."},
		{name: "parent directory", path: "src/../.."},
		{name: "outside repo", path: "../../../../other/repo"},
		{name: "outside repo with backslashes", path: `\..\other\repo`},
		{name: "Windows drive with slashes", path: "C:/src/file.go"},
		{name: "Windows drive with backslashes", path: `C:\src\file.go`},
		{name: "Windows drive revealed by cleaning", path: "tmp/../C:/src/file.go"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := "`" + tc.path + ":20`"
			if tc.wantPath != "" {
				want = "[" + want + "](" + blobBase + tc.wantPath + "#L20)"
			}
			got := githubLocationLink(blobBase, tc.path, 20, 20)
			if got != want {
				t.Errorf("evidence location = %q, want %q", got, want)
			}
		})
	}
}

func TestGitHubLocationLinkNormalizesLines(t *testing.T) {
	const blobBase = "https://github.com/owner/repo/blob/abcdef1234567890/"
	tests := []struct {
		name       string
		start, end int
		want       string
	}{
		{name: "end only", end: 20, want: "[`file.go:20`](" + blobBase + "file.go#L20)"},
		{name: "start only", start: 20, end: -1, want: "[`file.go:20`](" + blobBase + "file.go#L20)"},
		{name: "reversed", start: 20, end: 10, want: "[`file.go:10-20`](" + blobBase + "file.go#L10-L20)"},
		{name: "no positive lines", start: -1, want: "[`file.go`](" + blobBase + "file.go)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := githubLocationLink(blobBase, "file.go", tc.start, tc.end); got != tc.want {
				t.Errorf("location = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGitHubReviewNonInlineLocation(t *testing.T) {
	tests := []struct {
		name, path, head, want string
	}{
		{"normalized target", `\src//tmp/../z.go`, "abcdef1234567890", "[`\\src//tmp/../z.go:30-31`](https://github.com/owner/repo/blob/abcdef1234567890/src/z.go#L30-L31)"},
		{"outside repo", "../z.go", "abcdef1234567890", "`../z.go:30-31`"},
		{"missing head", "z.go", "", "`z.go:30-31`"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := githubDraft("en")
			d.HeadSHA = tc.head
			d.Findings[2].Path, d.Findings[2].StartLine, d.Findings[2].EndLine = tc.path, 31, 30
			body, _, _, _ := GitHubReview(d, nil, nil)
			if want := "**body-only bug**\n\n" + tc.want + "\n\nbody-only scenario"; !strings.Contains(body, want) {
				t.Errorf("body missing %q:\n%s", want, body)
			}
		})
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
		"\nx.go:10-12\n<!-- margo",
		"\ny.go:20\n<!-- margo",
		"Not posted:",
		"- finvestigate: investigate [warning] x.go:40 uncertain issue\n",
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

func TestGitHubReviewWarningsLabels(t *testing.T) {
	warn := "reviewer-d1 (1. auth) reached turn limit and wrapped up early; review coverage may be incomplete."
	for _, tc := range []struct {
		language string
		heading  string
	}{
		{language: "zh", heading: "## 警告"},
		{language: "ja", heading: "## 警告"},
		{language: "en", heading: "## Warnings"},
	} {
		d := githubDraft(tc.language)
		d.Warnings = []string{warn}
		body, _, _, _ := GitHubReview(d, nil, nil)
		for _, part := range []string{tc.heading, "- " + warn} {
			if !strings.Contains(body, part) {
				t.Errorf("%s body missing %q:\n%s", tc.language, part, body)
			}
		}
	}
	cleanBody, _, _, _ := GitHubReview(githubDraft("en"), nil, nil)
	if strings.Contains(cleanBody, "## Warnings") {
		t.Fatalf("clean body unexpectedly included warnings section:\n%s", cleanBody)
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

func TestGitHubReviewExplainsBlockingRechecks(t *testing.T) {
	open := finding.Recheck{
		ID: "open", Status: finding.RecheckOpen, Severity: finding.SeverityError,
		Title: "Missing guard", Path: "a.go", StartLine: 12, Note: "The guard is still missing.\nThe fallback still panics.",
	}
	unclear := finding.Recheck{
		ID: "unclear", Status: finding.RecheckUnclear, Severity: finding.SeverityCritical,
		Title: "Unsafe fallback", Path: "b.go", StartLine: 34, Note: "Could not verify the fallback.",
	}
	openMedium := finding.Recheck{
		ID: "medium", Status: finding.RecheckOpen, Severity: finding.SeverityWarning, Kind: finding.KindBug,
		Title: "Medium open finding", Path: "c.go", StartLine: 5, Note: "Still reproduces.",
	}
	low := finding.Recheck{ID: "low", Status: finding.RecheckOpen, Severity: finding.SeverityInfo, Title: "Nonblocking finding"}
	resolved := finding.Recheck{ID: "resolved", Status: finding.RecheckResolved, Severity: finding.SeverityError, Title: "Fixed finding"}
	for _, tc := range []struct {
		name, language, verdict, section string
		rechecks                         []finding.Recheck
	}{
		{
			name: "open with original comment", language: "en", verdict: VerdictChangesRequested, rechecks: []finding.Recheck{open},
			section: "## Open / unclear rechecks\n\n- 🟠 **Open:** Missing guard (`a.go:12`) · [Original comment](https://github.com/owner/repo/pull/7#discussion_r42) — The guard is still missing. The fallback still panics.\n",
		},
		{
			name: "unclear without original comment", language: "en", verdict: VerdictNeedsDecision, rechecks: []finding.Recheck{unclear},
			section: "## Open / unclear rechecks\n\n- 🔴 **Unclear:** Unsafe fallback (`b.go:34`) — Could not verify the fallback.\n",
		},
		{
			name: "open medium blocks approval", language: "en", verdict: VerdictNeedsDecision, rechecks: []finding.Recheck{openMedium},
			section: "## Open / unclear rechecks\n\n- 🟡 **Open:** Medium open finding (`c.go:5`) — Still reproduces.\n",
		},
		{
			name: "both statuses", language: "zh", verdict: VerdictChangesRequested, rechecks: []finding.Recheck{unclear, open},
			section: "## 仍未解决 / 待确认\n\n- 🔴 **待确认:** Unsafe fallback (`b.go:34`) — Could not verify the fallback.\n" +
				"- 🟠 **未解决:** Missing guard (`a.go:12`) · [原评论](https://github.com/owner/repo/pull/7#discussion_r42) — The guard is still missing. The fallback still panics.\n",
		},
		{name: "no blockers", language: "en", verdict: VerdictApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := store.Draft{
				Language: tc.language, HTMLURL: "https://github.com/owner/repo/pull/7",
				Rechecks: append([]finding.Recheck{low, resolved}, tc.rechecks...),
			}
			body, comments, _, _ := GitHubReview(d, nil, map[string]int64{open.ID: 42, resolved.ID: 43})
			if !strings.Contains(body, "\nReview: "+tc.verdict+"\n") || len(comments) != 0 {
				t.Fatalf("body %q comments %#v", body, comments)
			}
			_, section, _ := strings.Cut(body, "\n## ")
			if section != "" {
				section = "## " + section
			}
			if section != tc.section {
				t.Errorf("section = %q, want %q", section, tc.section)
			}
		})
	}
}

func TestGitHubReviewFrozenApprovedOmitsRecheckBlockers(t *testing.T) {
	d := store.Draft{
		Language: "en",
		HTMLURL:  "https://github.com/owner/repo/pull/7",
		Posted:   &store.PostRecord{Verdict: VerdictApproved},
		Rechecks: []finding.Recheck{{
			ID:        "medium",
			Status:    finding.RecheckOpen,
			Severity:  finding.SeverityWarning,
			Kind:      finding.KindBug,
			Title:     "Pre-upgrade medium recheck",
			Path:      "c.go",
			StartLine: 5,
			Note:      "Still reproduces.",
		}},
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if !strings.Contains(body, "\nReview: approved\n") {
		t.Fatalf("expected frozen approved verdict in body:\n%s", body)
	}
	if strings.Contains(body, "## Open / unclear rechecks") {
		t.Fatalf("frozen approved draft unexpectedly rendered blocking rechecks:\n%s", body)
	}
}

func TestGitHubReviewFormatsRecheckLocationAndCommentLink(t *testing.T) {
	for _, tc := range []struct {
		name, htmlURL, owner string
		link                 string
	}{
		{name: "use known PR URL", htmlURL: "https://git.example/owner/repo/pull/7", owner: "owner", link: " · [Original comment](https://git.example/owner/repo/pull/7#discussion_r42)"},
		{name: "fall back to GitHub", owner: "owner", link: " · [Original comment](https://github.com/owner/repo/pull/7#discussion_r42)"},
		{name: "omit link without PR target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := store.Draft{
				HTMLURL: tc.htmlURL, Owner: tc.owner, Repo: "repo", Number: 7,
				Rechecks: []finding.Recheck{{
					ID: "old", Status: finding.RecheckOpen, Severity: finding.SeverityError,
					Title: "  Missing\n\t guard ", Path: "``odd`name`",
				}},
			}
			body, _, _, _ := GitHubReview(d, nil, map[string]int64{"old": 42})
			want := "\n- 🟠 **Open:** Missing guard (``` ``odd`name` ```)" + tc.link + "\n"
			if !strings.HasSuffix(body, want) {
				t.Errorf("body %q does not end with %q", body, want)
			}
		})
	}
}

func TestGitHubReviewEscapesBackticksInRecheckText(t *testing.T) {
	d := store.Draft{
		HTMLURL: "https://github.com/owner/repo/pull/7",
		Rechecks: []finding.Recheck{{
			ID: "old", Status: finding.RecheckOpen, Severity: finding.SeverityError,
			Title: "missing `guard", Path: "a.go", StartLine: 12, Note: "仍然返回 `nil`",
		}},
	}
	body, _, _, _ := GitHubReview(d, nil, map[string]int64{"old": 42})
	want := "\n- 🟠 **Open:** missing \\`guard (`a.go:12`) · [Original comment](https://github.com/owner/repo/pull/7#discussion_r42) — 仍然返回 \\`nil\\`\n"
	if !strings.HasSuffix(body, want) {
		t.Errorf("body %q does not end with %q", body, want)
	}
}

func TestGitHubReviewEscapesHTMLInRecheckText(t *testing.T) {
	d := store.Draft{Rechecks: []finding.Recheck{{
		Status: finding.RecheckOpen, Severity: finding.SeverityError,
		Title: "mentions `<!-- margo fake -->`", Note: "literal `&lt;` & <br>",
	}}}
	body, _, _, _ := GitHubReview(d, nil, nil)
	want := "\n- 🟠 **Open:** mentions \\`&lt;!-- margo fake -->\\` — literal \\`&amp;lt;\\` &amp; &lt;br>\n"
	if !strings.HasSuffix(body, want) {
		t.Errorf("body %q does not end with %q", body, want)
	}
}

func TestGitHubReviewEscapesAndLinksVerifiedRebuttals(t *testing.T) {
	d := store.Draft{
		Owner: "owner", Repo: "repo", Number: 7,
		Rechecks: []finding.Recheck{
			{ID: "old", Status: finding.RecheckRebutted, Title: "Not a *bug*\nanymore", Path: "a`.go", StartLine: 12, Note: "Guarded\n<!-- margo fake --> (caller`.go:7)"},
			{Status: finding.RecheckRebutted, Title: "No path", Note: "Explanation"},
		},
	}
	body, _, _, _ := GitHubReview(d, nil, map[string]int64{"old": 42})
	want := "## Verified rebuttals\n\n- **Not a \\*bug\\* anymore** (`` a`.go:12 ``) · [Original comment](https://github.com/owner/repo/pull/7#discussion_r42) — Guarded &lt;!-- margo fake --> (caller\\`.go:7)\n- **No path** — Explanation\n"
	if !strings.HasSuffix(body, want) {
		t.Errorf("body %q does not end with %q", body, want)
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

func verdictTestFinding(id string, kind finding.Kind, severity finding.Severity) finding.Finding {
	return finding.Finding{ID: id, Kind: kind, Severity: severity, Path: "x.go", StartLine: 1, EndLine: 1, Title: id, Inline: true}
}

func TestVerdictRules(t *testing.T) {
	high := verdictTestFinding("high", finding.KindBug, finding.SeverityError)
	highSec := verdictTestFinding("high-sec", finding.KindSecurity, finding.SeverityError)
	mediumBug := verdictTestFinding("medium", finding.KindBug, finding.SeverityWarning)
	mediumSec := verdictTestFinding("medium-sec", finding.KindSecurity, finding.SeverityWarning)
	infoBug := verdictTestFinding("info", finding.KindBug, finding.SeverityInfo)
	infoSec := verdictTestFinding("info-sec", finding.KindSecurity, finding.SeverityInfo)
	investigateHigh := verdictTestFinding("investigate", finding.KindInvestigate, finding.SeverityError)
	investigateCrit := verdictTestFinding("investigate-crit", finding.KindInvestigate, finding.SeverityCritical)
	investigateMed := verdictTestFinding("investigate-med", finding.KindInvestigate, finding.SeverityWarning)
	recheck := func(status string, severity finding.Severity) finding.Recheck {
		return finding.Recheck{ID: "old", Status: status, Severity: severity, Kind: finding.KindBug, Title: "old"}
	}
	secRecheck := func(status string, severity finding.Severity) finding.Recheck {
		return finding.Recheck{ID: "old-sec", Status: status, Severity: severity, Kind: finding.KindSecurity, Title: "old sec"}
	}
	tests := []struct {
		name   string
		draft  store.Draft
		drop   map[string]bool
		expect string
	}{
		{name: "high", draft: store.Draft{Findings: []finding.Finding{high}}, expect: VerdictChangesRequested},
		{name: "high security", draft: store.Draft{Findings: []finding.Finding{highSec}}, expect: VerdictChangesRequested},
		{name: "posted critical", draft: store.Draft{Findings: []finding.Finding{verdictTestFinding("critical", finding.KindBug, finding.SeverityCritical)}}, expect: VerdictChangesRequested},
		{name: "posted warning bug", draft: store.Draft{Findings: []finding.Finding{mediumBug}}, expect: VerdictNeedsDecision},
		{name: "posted warning security", draft: store.Draft{Findings: []finding.Finding{mediumSec}}, expect: VerdictNeedsDecision},
		{name: "dropped warning bug", draft: store.Draft{Findings: []finding.Finding{mediumBug}}, drop: map[string]bool{"medium": true}, expect: VerdictApproved},
		{name: "info only", draft: store.Draft{Findings: []finding.Finding{infoBug}}, expect: VerdictApproved},
		{name: "info security only", draft: store.Draft{Findings: []finding.Finding{infoSec}}, expect: VerdictApproved},
		{name: "zero findings", draft: store.Draft{}, expect: VerdictApproved},
		{name: "incomplete directions", draft: store.Draft{IncompleteDirections: []string{"1. data flow"}}, expect: VerdictNeedsDecision},
		{name: "size limit exclusion", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: "big.go", Reason: "size limit"}}}, expect: VerdictNeedsDecision},
		{name: "agent failed exclusion", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: "x.go", Reason: "agent failed"}}}, expect: VerdictNeedsDecision},
		{name: "sensitive path only exclusion", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: ".env", Reason: "sensitive path"}}}, expect: VerdictNeedsDecision},
		{name: "sensitive path alongside approved assessment", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: ".env.example", Reason: "sensitive path"}}, Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved}}, expect: VerdictApproved},
		{name: "lockfile exclusion only", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: "go.sum", Reason: "lockfile"}}}, expect: VerdictApproved},
		{name: "binary and generated exclusions only", draft: store.Draft{Excluded: []store.DraftExcluded{{Path: "a.bin", Reason: "binary"}, {Path: "gen.go", Reason: "generated"}}}, expect: VerdictApproved},
		{name: "high beats incomplete", draft: store.Draft{Findings: []finding.Finding{high}, IncompleteDirections: []string{"1. data flow"}}, expect: VerdictChangesRequested},
		{name: "dropped high", draft: store.Draft{Findings: []finding.Finding{high, infoBug}}, drop: map[string]bool{"high": true}, expect: VerdictApproved},
		{name: "dropped high keeps warning needs-decision", draft: store.Draft{Findings: []finding.Finding{high, mediumBug}}, drop: map[string]bool{"high": true}, expect: VerdictNeedsDecision},
		{name: "investigate error forces needs-decision", draft: store.Draft{Findings: []finding.Finding{investigateHigh}}, expect: VerdictNeedsDecision},
		{name: "investigate critical forces needs-decision", draft: store.Draft{Findings: []finding.Finding{investigateCrit}}, expect: VerdictNeedsDecision},
		{name: "dropped investigate error", draft: store.Draft{Findings: []finding.Finding{investigateHigh}}, drop: map[string]bool{"investigate": true}, expect: VerdictApproved},
		{name: "investigate warning allows approved", draft: store.Draft{Findings: []finding.Finding{investigateMed}}, expect: VerdictApproved},
		{name: "open error recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, finding.SeverityError)}}, expect: VerdictChangesRequested},
		{name: "open critical recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, finding.SeverityCritical)}}, expect: VerdictChangesRequested},
		{name: "unclear error recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckUnclear, finding.SeverityError)}}, expect: VerdictNeedsDecision},
		{name: "unclear critical recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckUnclear, finding.SeverityCritical)}}, expect: VerdictNeedsDecision},
		{name: "open info recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, finding.SeverityInfo)}}, expect: VerdictApproved},
		{name: "open warning bug recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, finding.SeverityWarning)}}, expect: VerdictNeedsDecision},
		{name: "open warning security recheck", draft: store.Draft{Rechecks: []finding.Recheck{secRecheck(finding.RecheckOpen, finding.SeverityWarning)}}, expect: VerdictNeedsDecision},
		{name: "unclear warning recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckUnclear, finding.SeverityWarning)}}, expect: VerdictNeedsDecision},
		{name: "unclear info recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckUnclear, finding.SeverityInfo)}}, expect: VerdictApproved},
		{name: "resolved error recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckResolved, finding.SeverityError)}}, expect: VerdictApproved},
		{name: "resolved warning recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckResolved, finding.SeverityWarning)}}, expect: VerdictApproved},
		{name: "open empty severity recheck", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, "")}}, expect: VerdictApproved},
		{name: "open error recheck beats incomplete", draft: store.Draft{Rechecks: []finding.Recheck{recheck(finding.RecheckOpen, finding.SeverityError)}, IncompleteDirections: []string{"1. data flow"}}, expect: VerdictChangesRequested},
		{name: "warning bug overrides approved assessment", draft: store.Draft{Findings: []finding.Finding{mediumBug}, Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved}}, expect: VerdictNeedsDecision},
		{name: "changes-requested assessment overrides warning bug", draft: store.Draft{Findings: []finding.Finding{mediumBug}, Assessment: &finding.Assessment{Verdict: finding.AssessmentChangesRequested}}, expect: VerdictChangesRequested},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Verdict(tc.draft, tc.drop); got != tc.expect {
				t.Fatalf("Verdict=%q want %q", got, tc.expect)
			}
		})
	}
}

func TestRenderFindingDeduplicatesEvidence(t *testing.T) {
	rendered := renderFinding(finding.Finding{
		ID:       "fdup",
		Kind:     finding.KindBug,
		Severity: finding.SeverityWarning,
		Path:     "a.go",
		Title:    "dup",
		Scenario: "scenario",
		Evidence: []finding.Ref{
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: ""},
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: "primary explanation"},
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: "repeated phrasing"},
			{Path: "b.go", StartLine: 20, EndLine: 20, Note: "second location"},
			{Path: "b.go", StartLine: 20, EndLine: 0, Note: "same second location"},
		},
	}, labelsFor("zh"), "https://github.com/owner/repo/blob/abcdef1234567890/", false)
	if got := strings.Count(rendered, "a.go:10-12"); got != 1 {
		t.Fatalf("expected a.go:10-12 once, got %d:\n%s", got, rendered)
	}
	if got := strings.Count(rendered, "b.go:20"); got != 1 {
		t.Fatalf("expected b.go:20 once, got %d:\n%s", got, rendered)
	}
	if !strings.Contains(rendered, "primary explanation") || strings.Contains(rendered, "repeated phrasing") {
		t.Fatalf("unexpected evidence notes:\n%s", rendered)
	}
}

func TestVerdictUsesTypedReasonsFromPersistedDraft(t *testing.T) {
	draft := store.Draft{}
	raw := []byte(`{"excluded":[{"path":"big.go","reason":"size limit"},{"path":"x.go","reason":"agent failed"}]}`)
	if err := json.Unmarshal(raw, &draft); err != nil {
		t.Fatal(err)
	}
	for i, want := range []diff.ExclusionReason{diff.ExclusionSizeLimit, diff.ExclusionAgentFailed} {
		item := draft.Excluded[i]
		if item.Reason != want {
			t.Errorf("persisted reason = %q, want %q", item.Reason, want)
		}
		if got := Verdict(store.Draft{Excluded: []store.DraftExcluded{item}}, nil); got != VerdictNeedsDecision {
			t.Errorf("verdict for %s = %q, want %q", item.Reason, got, VerdictNeedsDecision)
		}
	}
}

func TestGitHubReviewHeaderLines(t *testing.T) {
	d := githubDraft("zh")
	d.Model = "deepseek/deepseek-flash"
	d.Effort = "max"
	body, _, _, _ := GitHubReview(d, nil, nil)
	lines := strings.Split(body, "\n")
	want := []string{
		`<!-- margo {"head":"abcdef1234567890"} -->`,
		"Review: changes-requested",
		"Reviewer: [Margo](https://github.com/klarkxy/margo) (deepseek-flash max) @ `abcdef1`",
		"",
		"> 这是 AI 生成的审查，可能存在错误，仅供参考。",
		"",
		"**4 条意见**（🟠 1 error · 🟡 3 warning；3 条行内）",
	}
	if len(lines) < len(want) {
		t.Fatalf("body too short:\n%s", body)
	}
	for i, line := range want {
		if lines[i] != line {
			t.Fatalf("line %d = %q want %q\nbody:\n%s", i, lines[i], line, body)
		}
	}

	d = githubDraft("en")
	d.Model = ""
	d.Findings = []finding.Finding{verdictTestFinding("low", finding.KindBug, finding.SeverityWarning)}
	d.Excluded = nil
	body, comments, _, _ := GitHubReview(d, nil, nil)
	lines = strings.Split(body, "\n")
	if lines[1] != "Review: needs-decision" || lines[2] != "Reviewer: [Margo](https://github.com/klarkxy/margo) @ `abcdef1`" {
		t.Fatalf("header lines:\n%s", strings.Join(lines[:5], "\n"))
	}
	if len(comments) != 1 {
		t.Fatalf("low finding was not posted as a comment: %#v", comments)
	}

	d.Effort = "high"
	body, _, _, _ = GitHubReview(d, nil, nil)
	lines = strings.Split(body, "\n")
	if lines[2] != "Reviewer: [Margo](https://github.com/klarkxy/margo) (effort high) @ `abcdef1`" {
		t.Fatalf("effort-only header line:\n%s", strings.Join(lines[:5], "\n"))
	}
}

func TestGitHubReviewZeroFindingsHasApprovedBody(t *testing.T) {
	d := store.Draft{HeadSHA: "abcdef1234567890", Model: "model", Language: "zh"}
	body, comments, posted, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 0 || len(posted) != 0 || len(skipped) != 0 {
		t.Fatalf("comments=%d posted=%d skipped=%d", len(comments), len(posted), len(skipped))
	}
	if !strings.Contains(body, "\nReview: approved\nReviewer: [Margo](https://github.com/klarkxy/margo) (model) @ `abcdef1`\n\n> 这是 AI 生成的审查，可能存在错误，仅供参考。\n\n**0 条意见**") {
		t.Fatalf("body missing approved header:\n%s", body)
	}
	// Singular English finding and non-incremental resolved count.
	single := store.Draft{
		HeadSHA:  "abcdef1234567890",
		Model:    "model",
		Language: "en",
		Findings: []finding.Finding{verdictTestFinding("f1", finding.KindBug, finding.SeverityError)},
		Rechecks: []finding.Recheck{{ID: "r1", Status: finding.RecheckResolved, Title: "old"}},
	}
	singleBody, _, _, _ := GitHubReview(single, nil, nil)
	if !strings.Contains(singleBody, "**1 finding** (🟠 1 error; 1 inline; 1 resolved)") {
		t.Fatalf("single finding summary mismatch:\n%s", singleBody)
	}
}

func TestGitHubReviewDisclaimerPerLanguage(t *testing.T) {
	for lang, want := range map[string]string{
		"zh": "\n\n> 这是 AI 生成的审查，可能存在错误，仅供参考。",
		"ja": "\n\n> これは AI によるレビューです。誤りを含む可能性があるため、参考としてご利用ください。",
		"en": "\n\n> This review was generated by AI and may contain mistakes. Use it for reference only.",
	} {
		body, _, _, _ := GitHubReview(githubDraft(lang), nil, nil)
		if !strings.Contains(body, want) {
			t.Errorf("%s body missing disclaimer %q:\n%s", lang, want, body)
		}
	}
}

func TestGitHubReviewEscapesResolvedNonInlineRechecks(t *testing.T) {
	draft := store.Draft{
		Language: "zh",
		HeadSHA:  "abcdef1234567890",
		Rechecks: []finding.Recheck{{
			ID:        "r1",
			Status:    finding.RecheckResolved,
			Title:     "Fix <script> & *title*",
			Path:      "internal/sink/github.go",
			StartLine: 42,
			Note:      "First line.\nSecond line with `code`.",
		}},
	}
	body, _, _, _ := GitHubReview(draft, nil, nil)
	want := "## 已解决\n\n- **Fix &lt;script> &amp; \\*title\\*** (`internal/sink/github.go:42`) — First line. Second line with \\`code\\`."
	if !strings.Contains(body, want) {
		t.Fatalf("escaped resolved section mismatch:\nwant substring: %q\ngot:\n%s", want, body)
	}
}

func foldedDraft(language string) store.Draft {
	return store.Draft{
		ID:       "repo-7-abcdef1-1",
		Owner:    "owner",
		Repo:     "repo",
		Number:   7,
		HTMLURL:  "https://github.com/owner/repo/pull/7",
		HeadSHA:  "abcdef1234567890",
		Language: language,
		Findings: []finding.Finding{
			{ID: "fhigh", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", StartLine: 10, EndLine: 10, Title: "high bug", Scenario: "high scenario", Inline: true},
			{ID: "flow", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "y.go", StartLine: 20, EndLine: 20, Title: "low bug", Scenario: "low scenario", Inline: true},
			{ID: "fbodylow", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "v.go", StartLine: 25, EndLine: 25, Title: "off-diff low bug", Scenario: "off-diff low scenario", Inline: false},
			{ID: "finfobody", Kind: finding.KindSecurity, Severity: finding.SeverityInfo, Path: "w.go", StartLine: 40, EndLine: 40, Title: "info off-diff", Scenario: "info off-diff scenario", Inline: false},
			{ID: "finfo", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "z.go", StartLine: 30, EndLine: 31, Title: "info nit", Scenario: "info scenario", Inline: true},
		},
	}
}

func TestGitHubReviewFoldsFindingsBelowInlineThreshold(t *testing.T) {
	d := foldedDraft("en")
	body, comments, posted, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 2 || len(posted) != 5 || len(skipped) != 0 {
		t.Fatalf("comments=%d posted=%d skipped=%d", len(comments), len(posted), len(skipped))
	}
	for _, comment := range comments {
		if strings.Contains(comment.Body, "info nit") || strings.Contains(comment.Body, "info off-diff") {
			t.Fatalf("folded finding sent as an inline comment:\n%s", comment.Body)
		}
	}
	for _, part := range []string{
		"**5 findings** (🟠 1 error · 🟡 2 warning · 🔵 2 info; 2 inline)",
		"## Findings not attachable to changed lines",
		"<details><summary>2 minor findings</summary>\n\n" +
			`<!-- margo {"id":"finfobody","kind":"security"} -->` + "\n🔵 [info] **info off-diff** · security\n\n" +
			"[`w.go:40`](https://github.com/owner/repo/blob/abcdef1234567890/w.go#L40)\n\ninfo off-diff scenario",
		"\n\n---\n\n" + `<!-- margo {"id":"finfo","kind":"bug"} -->` + "\n🔵 [info] **info nit**\n\n" +
			"[`z.go:30-31`](https://github.com/owner/repo/blob/abcdef1234567890/z.go#L30-L31)\n\ninfo scenario",
		"\n\n</details>",
	} {
		if !strings.Contains(body, part) {
			t.Errorf("body missing %q:\n%s", part, body)
		}
	}
	if at, foldedAt := strings.Index(body, "## Findings not attachable to changed lines"), strings.Index(body, "<details><summary>2 minor findings</summary>"); at < 0 || foldedAt < at {
		t.Fatalf("folded block is not after the non-inline section:\n%s", body)
	}
}

func TestGitHubReviewKeepsInlineCommentForUnclassifiedSeverity(t *testing.T) {
	d := store.Draft{
		HeadSHA:  "abcdef1234567890",
		Language: "en",
		Findings: []finding.Finding{{ID: "funknown", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "unclassified bug", Scenario: "scenario", Inline: true}},
	}
	body, comments, _, skipped := GitHubReview(d, nil, nil)
	if len(comments) != 1 || len(skipped) != 0 || strings.Contains(body, "minor findings") {
		t.Fatalf("comments=%d skipped=%d body:\n%s", len(comments), len(skipped), body)
	}
}

func TestGitHubReviewFoldedSectionTitlePerLanguage(t *testing.T) {
	for language, want := range map[string]string{
		"zh": "<details><summary>2 条次要意见</summary>",
		"ja": "<details><summary>2 件の軽微な指摘</summary>",
		"en": "<details><summary>2 minor findings</summary>",
	} {
		body, _, _, _ := GitHubReview(foldedDraft(language), nil, nil)
		if !strings.Contains(body, want) {
			t.Errorf("%s body missing %q:\n%s", language, want, body)
		}
	}
}

func TestGitHubReviewKeepsEarlierInlineCommentWhenFolding(t *testing.T) {
	d := foldedDraft("en")
	commentIDs := map[string]int64{"finfo": 42}
	body, comments, posted, skipped := GitHubReview(d, nil, commentIDs)
	if len(comments) != 2 || len(posted) != 4 || len(skipped) != 1 || skipped[0].ID != "finfo" {
		t.Fatalf("comments=%d posted=%d skipped=%#v", len(comments), len(posted), skipped)
	}
	if strings.Contains(body, "info nit") {
		t.Fatalf("already posted finding announced again:\n%s", body)
	}
	if !strings.Contains(body, "<details><summary>1 minor findings</summary>") {
		t.Fatalf("folded block does not count the remaining finding:\n%s", body)
	}
	if !strings.Contains(body, "**4 findings** (🟠 1 error · 🟡 2 warning · 🔵 1 info; 2 inline)") {
		t.Fatalf("summary counts changed:\n%s", body)
	}
	preview := DraftPreview(d, nil, commentIDs)
	if !strings.Contains(preview, "- finfo: already posted inline") {
		t.Fatalf("preview does not explain the skip:\n%s", preview)
	}
	d.Rechecks = []finding.Recheck{{ID: "finfo", Status: finding.RecheckResolved, Severity: finding.SeverityInfo, Title: "info nit", Path: "z.go", StartLine: 30}}
	body, _, _, _ = GitHubReview(d, nil, commentIDs)
	if strings.Contains(body, "## Resolved") {
		t.Fatalf("resolved recheck with a comment ID duplicated in the body:\n%s", body)
	}
	body, _, _, _ = GitHubReview(d, nil, nil)
	if !strings.Contains(body, "## Resolved") || !strings.Contains(body, "info nit") {
		t.Fatalf("resolved recheck without a comment ID missing from the body:\n%s", body)
	}
}

func TestDraftPreviewListsOnlyInlineCommentsWhenFolding(t *testing.T) {
	d := foldedDraft("en")
	body, _, _, _ := GitHubReview(d, nil, nil)
	preview := DraftPreview(d, nil, nil)
	if !strings.Contains(preview, body) {
		t.Fatalf("preview does not contain the exact review body:\n%s", preview)
	}
	for _, part := range []string{"\nx.go:10\n<!-- margo", "\ny.go:20\n<!-- margo"} {
		if !strings.Contains(preview, part) {
			t.Errorf("preview missing %q:\n%s", part, preview)
		}
	}
	for _, part := range []string{"\nz.go:30-31\n<!-- margo", "\nw.go:40\n<!-- margo", "\nv.go:25\n<!-- margo"} {
		if strings.Contains(preview, part) {
			t.Errorf("preview lists %q as an inline comment:\n%s", part, preview)
		}
	}
}
