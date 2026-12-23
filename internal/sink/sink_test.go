package sink

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestIncompleteDirectionsInMarkdownAndTerminal(t *testing.T) {
	directions := []string{"1. data flow", "2. error paths"}
	markdown := Markdown(nil, Metadata{IncompleteDirections: directions})
	for _, part := range []string{"## Incomplete directions", "- 1. data flow", "- 2. error paths"} {
		if !strings.Contains(markdown, part) {
			t.Fatalf("markdown missing %q:\n%s", part, markdown)
		}
	}
	terminal := Terminal(nil, false, directions...)
	for _, part := range []string{"Incomplete directions:", "- 1. data flow", "- 2. error paths"} {
		if !strings.Contains(terminal, part) {
			t.Fatalf("terminal missing %q:\n%s", part, terminal)
		}
	}
}

func TestSortFindingsOrdersBySeverityRank(t *testing.T) {
	findings := []finding.Finding{
		{Severity: finding.SeverityLow, Path: "z.go", StartLine: 1},
		{Severity: finding.SeverityCritical, Path: "z.go", StartLine: 1},
		{Severity: finding.SeverityMedium, Path: "z.go", StartLine: 20},
		{Severity: finding.SeverityHigh, Path: "z.go", StartLine: 1},
		{Severity: finding.SeverityInfo, Path: "z.go", StartLine: 1},
		{Severity: finding.SeverityMedium, Path: "a.go", StartLine: 1},
		{Severity: finding.SeverityMedium, Path: "z.go", StartLine: 10},
	}
	SortFindings(findings)
	want := []finding.Severity{
		finding.SeverityCritical,
		finding.SeverityHigh,
		finding.SeverityMedium,
		finding.SeverityMedium,
		finding.SeverityMedium,
		finding.SeverityLow,
		finding.SeverityInfo,
	}
	for i, severity := range want {
		if findings[i].Severity != severity {
			t.Fatalf("findings[%d].Severity=%q want %q (full order %#v)", i, findings[i].Severity, severity, findings)
		}
	}
	if findings[2].Path != "a.go" || findings[3].Path != "z.go" || findings[3].StartLine != 10 || findings[4].Path != "z.go" || findings[4].StartLine != 20 {
		t.Fatalf("severity tie-breakers not preserved: %#v", findings)
	}
}

func TestWarningsInMarkdownAndMetadataJSON(t *testing.T) {
	warn := "reviewer-g1 reached token budget and wrapped up early; review coverage may be incomplete."
	meta := Metadata{Model: "fake", Warnings: []string{warn}}
	md := Markdown(nil, meta)
	for _, part := range []string{"## Warnings", "- " + warn} {
		if !strings.Contains(md, part) {
			t.Fatalf("markdown missing %q:\n%s", part, md)
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if !strings.Contains(string(raw), `"warnings"`) {
		t.Fatalf("metadata json missing warnings: %s", raw)
	}
	cleanMD := Markdown(nil, Metadata{Model: "fake"})
	if strings.Contains(cleanMD, "## Warnings") {
		t.Fatalf("clean markdown unexpectedly included warnings section:\n%s", cleanMD)
	}
}
