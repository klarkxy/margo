package sink

import (
	"strings"
	"testing"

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

func TestReviewLayout(t *testing.T) {
	d := store.Draft{Language: "zh", HeadSHA: "abcdef1234", Since: "1234567890",
		Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "审查范围", Direction: "设计说明"},
		Rechecks: []finding.Recheck{
			{ID: "a", Status: finding.RecheckResolved, Title: "旧问题", Note: "改用 `http://localhost:8080`。"},
			{ID: "b", Status: finding.RecheckResolved, Title: "原线程问题"},
		}}
	body, _, _, _ := GitHubReview(d, nil, map[string]int64{"b": 42})
	visible := visibleReview(t, body)
	for _, want := range []string{"2 条已解决", "已解决 (1)", "审查详情", labelsFor("zh").disclaimer} {
		if !strings.Contains(visible, want) {
			t.Fatalf("missing %q: %s", want, visible)
		}
	}
	for _, hidden := range []string{"Review:", "旧问题", "设计说明", "审查范围", "localhost"} {
		if strings.Contains(visible, hidden) {
			t.Fatalf("unexpected %q: %s", hidden, visible)
		}
	}
	if strings.Contains(body, "原线程问题") || !strings.Contains(body, "`http://localhost:8080`") {
		t.Fatal(body)
	}
	if v, ok := ParseReviewVerdict(body, d.HeadSHA); !ok || v != VerdictApproved || strings.Count(visible, "通过") != 1 {
		t.Fatal(body)
	}

	d.Rechecks = []finding.Recheck{{ID: "d", Status: finding.RecheckUnclear, Severity: finding.SeverityWarning, Title: "检查回退行为"}}
	body, _, _, _ = GitHubReview(d, nil, nil)
	visible = visibleReview(t, body)
	if strings.Contains(visible, "0 条意见") || !strings.Contains(visible, "1 条待处理") || !strings.Contains(visible, "检查回退行为") {
		t.Fatal(visible)
	}
}

func TestActionableTitlesSurviveFolding(t *testing.T) {
	for _, mode := range []string{store.InlineMinSeverityCritical, store.InlineMinSeverityNone, store.InlineMinSeverityWarning} {
		d := foldedDraft("en")
		d.InlineMinSeverity = mode
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Direction: "Confirm the fallback.\n- Alternative design.", Summary: "Full scope."}
		body, _, _, _ := GitHubReview(d, nil, nil)
		visible := visibleReview(t, body)
		for _, s := range []string{"Confirm the fallback.", "high bug", "x.go:10", "low bug"} {
			if !strings.Contains(visible, s) {
				t.Fatalf("%s missing %q in %s", mode, s, visible)
			}
		}
		for _, s := range []string{"Alternative design.", "Full scope.", "info nit"} {
			if strings.Contains(visible, s) || !strings.Contains(body, s) {
				t.Fatalf("%s expected %q folded in %s", mode, s, body)
			}
		}
	}
}

func TestCompactReviewKeepsHistoryAfterCurrentFindings(t *testing.T) {
	d := foldedDraft("en")
	d.InlineMinSeverity = store.InlineMinSeverityNone
	d.Findings[0].Scenario = strings.Repeat("x", summaryOnlyBudget)
	d.Rechecks = []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "Previous issue"}}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if len(ParseBodyFindingIDs(body)) != len(d.Findings) || strings.Count(body, "<details>") != strings.Count(body, "</details>") || !strings.Contains(body, "Previous issue") || strings.Index(body, "Previous issue") < strings.Index(body, "info nit") || !strings.HasSuffix(body, labelsFor("en").disclaimer+"\n") {
		t.Fatal("compact review lost findings, history ordering or footer")
	}
	if visible := visibleReview(t, body); !strings.Contains(visible, "high bug") || strings.Contains(visible, "Previous issue") {
		t.Fatal(visible)
	}
}
