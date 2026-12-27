package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildReportMatchingAndDuplicates(t *testing.T) {
	evalCase := Case{Name: "case", Expected: []Expected{
		{ID: "D1", Path: "x.go", StartLine: 100, EndLine: 105},
		{ID: "D2", Path: "x.go", StartLine: 200, EndLine: 202},
	}}
	actual := []finding.Finding{
		{ID: "a", Path: "x.go", StartLine: 110, EndLine: 112, Title: "first"},
		{ID: "b", Path: "x.go", StartLine: 112, EndLine: 114, Title: "duplicate"},
		{ID: "c", Path: "other.go", StartLine: 1, EndLine: 2, Title: "unmatched"},
	}
	result := review.Result{
		Findings:   actual,
		Candidates: []finding.Candidate{{ID: "c1", Title: "rejected"}},
	}
	report := buildReport(evalCase, "model", "", "survey", time.Second, result)
	if report.MatchedExpected != 1 || report.AutoRecall != 0.5 {
		t.Fatalf("bad recall: %#v", report)
	}
	if report.Expected[0].Matched == nil || report.Expected[0].Matched.ID != "a" {
		t.Fatalf("D1 not matched to first actual: %#v", report.Expected[0])
	}
	if report.Expected[0].Status != "auto-matched" {
		t.Fatalf("bad auto status: %#v", report.Expected[0])
	}
	if len(report.UnmatchedActual) != 2 {
		t.Fatalf("unexpected unmatched list: %#v", report.UnmatchedActual)
	}
	if report.UnmatchedActual[0].DuplicateOf != "D1" {
		t.Fatalf("duplicate was not marked: %#v", report.UnmatchedActual[0])
	}
	if report.UnmatchedActual[1].DuplicateOf != "" {
		t.Fatalf("unrelated finding incorrectly marked duplicate: %#v", report.UnmatchedActual[1])
	}
}

func TestWriteReportIncludesAgentFailureSections(t *testing.T) {
	report := Report{Case: "case", Agents: []review.AgentReport{{Name: "reviewer-g1", Kind: "reviewer", Group: 1, Findings: 2}}, Failures: []review.Failure{{Agent: "reviewer-g2", Group: 2, Error: "boom"}}}
	dir := t.TempDir()
	if err := writeReports(dir, report); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"## Agents", "## Failures", "reviewer-g1", "reviewer-g2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report missing %q:\n%s", want, text)
		}
	}
}

func TestBuildReportSeparatesKnownFalseHits(t *testing.T) {
	evalCase := Case{
		Name: "case",
		Expected: []Expected{
			{ID: "E1", Path: "x.go", StartLine: 100, EndLine: 105},
		},
		KnownFalse: []Expected{
			{ID: "K1", Path: "y.go", StartLine: 200, EndLine: 204},
		},
	}
	result := review.Result{Findings: []finding.Finding{
		{ID: "expected-hit", Path: "x.go", StartLine: 103, EndLine: 106, Title: "real issue"},
		{ID: "known-hit", Path: "y.go", StartLine: 210, EndLine: 212, Title: "pre-existing issue"},
		{ID: "other", Path: "z.go", StartLine: 1, EndLine: 2, Title: "needs review"},
	}}
	report := buildReport(evalCase, "model", "", "survey", time.Second, result)
	if report.MatchedExpected != 1 || len(report.Expected) != 1 || report.Expected[0].Matched == nil || report.Expected[0].Matched.ID != "expected-hit" {
		t.Fatalf("expected match landed in wrong bucket: %#v", report.Expected)
	}
	if len(report.KnownFalseHits) != 1 {
		t.Fatalf("known false hits: %#v", report.KnownFalseHits)
	}
	hit := report.KnownFalseHits[0]
	if hit.KnownID != "K1" || hit.ActualID != "known-hit" || hit.Title != "pre-existing issue" || hit.StartLine != 210 || hit.EndLine != 212 {
		t.Fatalf("bad known false hit: %#v", hit)
	}
	if len(report.UnmatchedActual) != 1 || report.UnmatchedActual[0].ID != "other" {
		t.Fatalf("unmatched actual findings: %#v", report.UnmatchedActual)
	}
	if report.TotalActual != 3 || report.KnownFalseTotal != 1 {
		t.Fatalf("bad totals: total_actual=%d known_false_total=%d", report.TotalActual, report.KnownFalseTotal)
	}
	dir := t.TempDir()
	if err := writeReports(dir, report); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"- actual findings: 3",
		"- known false positives hit: 1/1",
		"## Known false positives reported",
		"| K1 | y.go:200-204 | known-hit | pre-existing issue | 210-212 |",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("markdown report missing %q:\n%s", want, text)
		}
	}
}

func TestWriteReportsErrorHeader(t *testing.T) {
	dir := t.TempDir()
	report := Report{Case: "case", Error: "boom"}
	if err := writeReports(dir, report); err != nil {
		t.Fatal(err)
	}
	jsonData, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(jsonData), `"error":`) {
		t.Fatalf("report.json missing error field:\n%s", jsonData)
	}
	mdData, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mdData), "- error: boom") {
		t.Fatalf("report.md missing error line:\n%s", mdData)
	}

	dir = t.TempDir()
	if err := writeReports(dir, Report{Case: "case"}); err != nil {
		t.Fatal(err)
	}
	jsonData, err = os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jsonData), `"error":`) {
		t.Fatalf("report.json unexpectedly contains error field:\n%s", jsonData)
	}
	mdData, err = os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mdData), "- error: ") {
		t.Fatalf("report.md unexpectedly contains error line:\n%s", mdData)
	}
}

func TestReportWithIncompleteCoverageCannotApprove(t *testing.T) {
	for _, status := range []store.CoverageStatus{store.CoverageFailed, store.CoveragePartial} {
		result := review.Result{
			Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved},
			Coverage:   &store.CoverageSummary{Status: status},
			Agents:     []review.AgentReport{{Kind: "planner", Stats: agent.Stats{Turns: 1}}},
		}
		r := buildReport(Case{Name: "case"}, "fake", "", "survey", time.Second, result)
		if r.Verdict != finding.AssessmentNeedsDecision || r.Coverage != status || r.hasPlannerVerdict() {
			t.Errorf("coverage=%s verdict=%q", r.Coverage, r.Verdict)
		}
	}
}
