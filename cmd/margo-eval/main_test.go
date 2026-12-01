package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/review"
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
		Verdicts:   []finding.Verdict{{ID: "c1", Verdict: "rejected", Reason: "not reachable"}},
	}
	report := buildReport(evalCase, "model", "", "independent", time.Second, result)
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
	if len(report.Rejected) != 1 || report.Rejected[0].Reason != "not reachable" {
		t.Fatalf("rejected candidate missing: %#v", report.Rejected)
	}
}

func TestWriteReportIncludesAgentFailureAndUnverifiedSections(t *testing.T) {
	report := Report{Case: "case", Agents: []review.AgentReport{{Name: "reviewer-g1", Kind: "reviewer", Group: 1, Findings: 2}}, Failures: []review.Failure{{Agent: "reviewer-g2", Group: 2, Error: "boom"}}, Unverified: []finding.Candidate{{ID: "c2", Title: "t", Path: "x.go", StartLine: 1, EndLine: 1}}}
	dir := t.TempDir()
	if err := writeReports(dir, report); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"## Agents", "## Failures", "## Unverified candidates", "reviewer-g1", "reviewer-g2", "c2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report missing %q:\n%s", want, text)
		}
	}
}
