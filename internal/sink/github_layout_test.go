package sink

import (
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	renderer "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
)

// Check what readers see before opening any disclosure. A substring check
// alone misses broken nesting, literal backticks and visible protocol lines.
func visibleReview(t *testing.T, body string) string {
	t.Helper()
	md := goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(renderer.WithUnsafe()))
	var rendered strings.Builder
	if err := md.Convert([]byte(body), &rendered); err != nil {
		t.Fatal(err)
	}
	doc, err := html.Parse(strings.NewReader(rendered.String()))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n.Type == html.TextNode {
			out.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if n.Data == "details" && c.Data != "summary" {
				continue
			}
			visit(c)
		}
	}
	visit(doc)
	return out.String()
}

func TestApprovedOverview(t *testing.T) {
	d := store.Draft{Language: "zh", HeadSHA: "abcdef1234", Model: "gateway/model", Effort: "high",
		Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "- 合并并发请求。\n- 取消请求已有测试。\n- 重试路径尚未覆盖。"}}
	body, _, _, _ := GitHubReview(d, nil, nil)
	const prefix = "Review: approved\nReviewer: [Margo](https://github.com/klarkxy/margo) (model high) @ `abcdef1`\n"
	visible := visibleReview(t, body)
	if !strings.HasPrefix(body, prefix) || !strings.Contains(visible, "合并并发请求。") || strings.Contains(body, "审查摘要") || strings.Contains(body, "0 条意见") ||
		strings.Contains(visible, "取消请求已有测试") || strings.Contains(visible, "重试路径尚未覆盖") || !strings.Contains(body, "取消请求已有测试。\n- 重试路径尚未覆盖。") {
		t.Fatal(body)
	}
}

func TestReviewLayout(t *testing.T) {
	d := store.Draft{Language: "zh", HeadSHA: "abcdef1234", Since: "1234567890",
		Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "审查范围", Direction: "设计说明"},
		Rechecks: []finding.Recheck{
			{ID: "a", Status: finding.RecheckResolved, Title: "旧问题", Note: "改用 `http://localhost:8080`。"},
			{ID: "b", Status: finding.RecheckResolved, Title: "原线程问题"},
		}}
	body, _, _, _ := GitHubReview(d, nil, map[string]int64{"b": 42})
	visible := visibleReview(t, body)
	for _, want := range []string{"2 条已解决", labelsFor("zh").disclaimer, "审查范围"} {
		if !strings.Contains(visible, want) {
			t.Fatalf("missing %q: %s", want, visible)
		}
	}
	for _, hidden := range []string{"审查详情", "旧问题", "设计说明", "localhost"} {
		if strings.Contains(visible, hidden) {
			t.Fatalf("unexpected %q: %s", hidden, visible)
		}
	}
	if strings.Contains(body, "原线程问题") || !strings.Contains(body, "`http://localhost:8080`") {
		t.Fatal(body)
	}
	if v, ok := ParseReviewVerdict(body, d.HeadSHA); !ok || v != VerdictApproved || !strings.Contains(visible, "🟢 建议合入") {
		t.Fatal(body)
	}

	d.Rechecks = []finding.Recheck{{ID: "d", Status: finding.RecheckUnclear, Severity: finding.SeverityWarning, Title: "检查回退行为"}}
	body, _, _, _ = GitHubReview(d, nil, nil)
	visible = visibleReview(t, body)
	if strings.Contains(visible, "0 条意见") || !strings.Contains(visible, "1 条待处理") || !strings.Contains(visible, "检查回退行为") {
		t.Fatal(visible)
	}
}

func TestFindingAppearsOnceWithReproduction(t *testing.T) {
	for _, mode := range []string{store.InlineMinSeverityCritical, store.InlineMinSeverityNone, store.InlineMinSeverityWarning} {
		d := foldedDraft("en")
		d.InlineMinSeverity = mode
		d.Findings = d.Findings[:1]
		d.Findings[0].Example = "Request page two."
		d.Findings[0].Fix = "Legacy repair suggestion"
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Direction: "Confirm the fallback.\n- Background.", Summary: "Full scope."}
		body, comments, _, _ := GitHubReview(d, nil, nil)
		visible := visibleReview(t, body)
		if strings.Contains(visible, "high bug") {
			t.Fatal(visible)
		}
		if !strings.Contains(visible, "🔴 Changes needed before merging") || strings.Contains(visible, "Confirm the fallback.") || !strings.Contains(body, "Confirm the fallback.") || !strings.Contains(visible, "Full scope.") {
			t.Fatal(visible)
		}
		combined := body
		for _, c := range comments {
			combined += c.Body
		}
		if strings.Count(combined, "high bug") != 1 || strings.Count(combined, "Request page two.") != 1 || strings.Contains(combined, "Legacy repair") {
			t.Fatal(combined)
		}
		if mode == store.InlineMinSeverityWarning && (len(comments) != 1 || strings.Contains(visibleReview(t, comments[0].Body), "Request page two.")) {
			t.Fatal(comments)
		}
	}
}

func TestCompactReviewKeepsHistoryAfterCurrentFindings(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityNone
	d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Validate requests."}
	d.Findings[0].Scenario = strings.Repeat("x", summaryOnlyBudget)
	d.Rechecks = []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "Previous issue"}}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if !strings.HasPrefix(body, "Review: changes-requested\nReviewer: [Margo]") || len(ParseBodyFindingIDs(body)) != len(d.Findings) || strings.Count(body, "<details>") != strings.Count(body, "</details>") || !strings.Contains(body, "Previous issue") || strings.Index(body, "Previous issue") < strings.Index(body, "info nit") || !strings.Contains(body, "## 🔴 Changes needed before merging\n\n> [!NOTE]\n> "+labelsFor("en").disclaimer) {
		t.Fatal("compact review lost findings, history ordering or disclaimer")
	}
	if visible := visibleReview(t, body); !strings.Contains(visible, "🔴 Changes needed before merging") || !strings.Contains(visible, "Validate requests.") || strings.Contains(visible, "high bug") || strings.Contains(visible, "Previous issue") {
		t.Fatal(visible)
	}
}

func TestIncompleteReviewPreservesMergeRecommendation(t *testing.T) {
	d := store.Draft{Language: "zh", HeadSHA: "12345678", Coverage: &store.CoverageSummary{Status: store.CoveragePartial}}
	for _, tc := range []struct{ title, verdict string }{
		{"⚪ 暂无法判断", VerdictNeedsDecision},
		{"🔴 建议修改后再合入", VerdictChangesRequested},
	} {
		body, _, _, _ := GitHubReview(d, nil, nil)
		visible := strings.TrimSpace(visibleReview(t, body))
		if v, ok := ParseReviewVerdict(body, d.HeadSHA); !ok || v != tc.verdict || !strings.Contains(visible, tc.title) || !strings.Contains(visible, "审查未完成") {
			t.Fatal(body)
		}
		d.Findings = foldedDraft("zh").Findings[:1]
	}
}

func TestMergeRecommendationMapping(t *testing.T) {
	info := finding.Finding{ID: "note", Kind: finding.KindBug, Severity: finding.SeverityInfo, Title: "Non-blocking note"}
	for _, tc := range []struct {
		name           string
		draft          store.Draft
		title, verdict string
	}{
		{"clean", store.Draft{}, "🟢 建议合入", VerdictApproved},
		{"folded note", store.Draft{Findings: []finding.Finding{info}}, "🟢 建议合入，附有意见", VerdictApproved},
		{"warning", store.Draft{Findings: foldedDraft("zh").Findings[1:2]}, "🟡 合入前需确认", VerdictNeedsDecision},
		{"decision without findings", store.Draft{Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision}}, "🟡 合入前需确认", VerdictNeedsDecision},
		{"error", store.Draft{Findings: foldedDraft("zh").Findings[:1]}, "🔴 建议修改后再合入", VerdictChangesRequested},
		{"pending", store.Draft{PendingRechecks: []string{"old"}}, "⚪ 暂无法判断", VerdictNeedsDecision},
		{"timeout", store.Draft{Excluded: []store.DraftExcluded{{Reason: diff.ExclusionTimedOut}}}, "⚪ 暂无法判断", VerdictNeedsDecision},
		{"dropped", store.Draft{Findings: []finding.Finding{info}, Posted: &store.PostRecord{Verdict: VerdictApproved, Dropped: []string{"note"}}}, "🟢 建议合入", VerdictApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.draft
			d.Language = "zh"
			d.HeadSHA = "abcdef1234"
			body, _, _, _ := GitHubReview(d, nil, nil)
			visible := visibleReview(t, body)
			prefix := "Review: " + tc.verdict + "\nReviewer: [Margo](https://github.com/klarkxy/margo) @ `abcdef1`\n"
			v, ok := ParseReviewVerdict(body, d.HeadSHA)
			if !ok || v != tc.verdict || !strings.HasPrefix(body, prefix) || strings.Count(body, "Reviewer: ") != 1 || !strings.Contains(visible, "Review: "+tc.verdict) || !strings.Contains(visible, "Reviewer: Margo") || !strings.Contains(visible, tc.title) || !strings.Contains(body, "\n## "+tc.title+"\n\n> [!NOTE]\n> "+labelsFor("zh").disclaimer) || strings.Count(visible, labelsFor("zh").disclaimer) != 1 {
				t.Fatal(body)
			}
		})
	}
}
func TestLargeReviewRetainsPendingAndResolvedRows(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityNone
	f := d.Findings[0]
	d.Findings = nil
	for i := range 150 {
		f.ID = fmt.Sprintf("f%d", i)
		f.Scenario = strings.Repeat("long", 500)
		f.Title = strings.Repeat("x", 100)
		d.Findings = append(d.Findings, f)
	}
	for i := range 160 {
		status := finding.RecheckOpen
		if i >= 80 {
			status = finding.RecheckResolved
		}
		d.Rechecks = append(d.Rechecks, finding.Recheck{ID: fmt.Sprintf("r%d", i), Title: fmt.Sprintf("row-%03d — keep this title", i), Severity: finding.SeverityError, Status: status, Note: strings.Repeat("文", 500)})
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if len([]rune(body)) > summaryOnlyBudget || len(ParseBodyFindingIDs(body)) != 150 || strings.Count(body, "keep this title") != 160 || strings.Count(body, "row-") != 160 || strings.Count(body, "<details>") != strings.Count(body, "</details>") {
		t.Fatalf("size %d, IDs %d, rechecks %d", len([]rune(body)), len(ParseBodyFindingIDs(body)), strings.Count(body, "row-"))
	}
	if got, ok := ParseReviewVerdict(body, d.HeadSHA); !ok || got != VerdictChangesRequested {
		t.Fatal("automation header changed")
	}
}
func TestDecisionLeadKeepsRationaleInHistory(t *testing.T) {
	d := store.Draft{Language: "zh", Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Direction: "历史背景。\n- 比较方案？\n是否保留原有行为？"}}
	body, _, _, _ := GitHubReview(d, nil, nil)
	visible := visibleReview(t, body)
	if !strings.Contains(visible, "是否保留原有行为？") || strings.Contains(visible, "历史背景") || strings.Contains(visible, "比较方案") || !strings.Contains(body, "历史背景") {
		t.Fatal(body)
	}
}
func TestSummaryOnlyRechecksWithoutFindings(t *testing.T) {
	d := store.Draft{Language: "en", HeadSHA: "abc", InlineMinSeverity: store.InlineMinSeverityNone}
	for i := range 100 {
		d.Rechecks = append(d.Rechecks, finding.Recheck{Status: finding.RecheckOpen, Severity: finding.SeverityError, Title: fmt.Sprintf("pending-%d", i), Note: strings.Repeat("x", 900)})
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if len([]rune(body)) > summaryOnlyBudget || strings.Count(body, "pending-") != 100 || strings.Contains(body, "0 review findings") {
		t.Fatal("lost pending rows or emitted an empty disclosure")
	}
}
func TestDecisionLeadLocales(t *testing.T) {
	for _, s := range []string{"既存の処理を維持しますか。", "当前行为与仓库规则冲突。", "This conflicts with the repository requirement.", "The change would violate the stated policy.", "The defaults contradict the repository guidance.", "当前策略不符合仓库要求。", "この変更は要件に反する。"} {
		if lead, rest := decisionLead("Background.\n" + s); lead != s || rest != "Background." {
			t.Fatalf("lead %q rest %q", lead, rest)
		}
	}
}
func TestLegacyDecisionIsNotOverwrittenByLaterBackground(t *testing.T) {
	const question = "The change conflicts with the repository requirement."
	const background = "The previous review noted defaults inconsistent with policy, which this change already fixes."
	if lead, rest := decisionLead(question + "\n" + background); lead != question || rest != background {
		t.Fatalf("lead %q, rest %q", lead, rest)
	}
	if lead, _ := decisionLead("There is no conflict with this rule."); lead != "" {
		t.Fatal(lead)
	}
}

func TestCriticalThresholdReview(t *testing.T) {
	d := foldedDraft("zh")
	d.InlineMinSeverity = store.InlineMinSeverityCritical
	d.Assessment = &finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Summary: "- 增加请求校验。\n- 验收缺口。", Direction: "保留旧行为吗？"}
	d.Findings = nil
	for i := range 32 {
		sev := finding.SeverityInfo
		switch {
		case i < 3:
			sev = finding.SeverityError
		case i < 21:
			sev = finding.SeverityWarning
		}
		id := fmt.Sprintf("item%02d", i)
		d.Findings = append(d.Findings, finding.Finding{ID: id, Kind: finding.KindBug, Severity: sev, Title: "问题详情" + id, Path: "x.go", StartLine: 1, EndLine: 1, Inline: i%2 == 0, Example: "复现步骤"})
	}
	d.Rechecks = []finding.Recheck{{ID: "old", Status: finding.RecheckOpen, Severity: finding.SeverityError, Title: "旧问题", Note: "复核记录"}}
	body, comments, _, _ := GitHubReview(d, nil, nil)
	visible := visibleReview(t, body)
	if len(comments) != 0 || len(ParseBodyFindingIDs(body)) != 32 || !strings.HasPrefix(body, "Review: changes-requested\nReviewer: [Margo](https://github.com/klarkxy/margo) @ `abcdef1`\n") {
		t.Fatal(body)
	}
	for _, want := range []string{"建议修改后再合入", labelsFor("zh").disclaimer, "增加请求校验。", "3 error", "18 warning", "11 info", "意见详情（32）"} {
		if !strings.Contains(visible, want) {
			t.Fatalf("missing %q: %s", want, visible)
		}
	}
	for _, hidden := range []string{"问题详情", "复现步骤", "验收缺口", "保留旧行为吗", "旧问题", "复核记录"} {
		if strings.Contains(visible, hidden) || !strings.Contains(body, hidden) {
			t.Fatalf("expected %q only inside details: %s", hidden, visible)
		}
	}
}
