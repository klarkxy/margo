package finding

import (
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func testSet() *diff.Set {
	return &diff.Set{Files: []*diff.File{{
		Path: "x.go",
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 5,
			Lines: []diff.Line{
				{Kind: diff.LineContext, HeadLine: 10},
				{Kind: diff.LineAdded, HeadLine: 11},
				{Kind: diff.LineAdded, HeadLine: 12},
				{Kind: diff.LineContext, HeadLine: 13},
				{Kind: diff.LineContext, HeadLine: 14},
			},
		}},
	}}}
}

func TestSeverityRank(t *testing.T) {
	tests := []struct {
		severity Severity
		want     int
	}{
		{SeverityCritical, 5},
		{SeverityHigh, 4},
		{SeverityMedium, 3},
		{SeverityLow, 2},
		{SeverityInfo, 1},
		{"", 0},
		{Severity("unknown"), 0},
	}
	for _, tc := range tests {
		if got := tc.severity.Rank(); got != tc.want {
			t.Errorf("Severity(%q).Rank()=%d want %d", tc.severity, got, tc.want)
		}
	}
}

func TestAnchorInsidePartialAndOutside(t *testing.T) {
	set := testSet()
	inside := Finding{Path: "x.go", StartLine: 11, EndLine: 12}
	Anchor(&inside, set)
	if !inside.Inline || inside.StartLine != 11 || inside.EndLine != 12 {
		t.Fatalf("inside range not inline: %#v", inside)
	}
	partial := Finding{Path: "x.go", StartLine: 8, EndLine: 12}
	Anchor(&partial, set)
	if !partial.Inline || partial.StartLine != 10 || partial.EndLine != 12 {
		t.Fatalf("partial range not shrunk: %#v", partial)
	}
	outside := Finding{Path: "x.go", StartLine: 30, EndLine: 32}
	Anchor(&outside, set)
	if outside.Inline {
		t.Fatalf("outside range became inline: %#v", outside)
	}
}

func TestDedupeMergesOverlappingSameKindAndPath(t *testing.T) {
	a := Finding{Kind: KindBug, Severity: SeverityLow, Path: "x.go", StartLine: 10, EndLine: 12, Title: "a", Evidence: []Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "a"}}}
	b := Finding{Kind: KindBug, Severity: SeverityHigh, Path: "x.go", StartLine: 12, EndLine: 14, Title: "b", Evidence: []Ref{{Path: "x.go", StartLine: 2, EndLine: 2, Note: "b"}}}
	c := Finding{Kind: KindSecurity, Severity: SeverityLow, Path: "x.go", StartLine: 10, EndLine: 12, Title: "c"}
	out := Dedupe([]Finding{a, b, c})
	if len(out) != 2 {
		t.Fatalf("got %d findings", len(out))
	}
	var merged Finding
	for _, f := range out {
		if f.Kind == KindBug {
			merged = f
		}
	}
	if merged.Severity != SeverityHigh || merged.StartLine != 10 || merged.EndLine != 14 || len(merged.Evidence) != 2 {
		t.Fatalf("bad merge: %#v", merged)
	}
}

func TestDedupeKeepsHighestSeverity(t *testing.T) {
	tests := []struct {
		name   string
		first  Severity
		second Severity
		want   Severity
	}{
		{name: "medium then critical", first: SeverityMedium, second: SeverityCritical, want: SeverityCritical},
		{name: "critical then medium", first: SeverityCritical, second: SeverityMedium, want: SeverityCritical},
		{name: "info then low", first: SeverityInfo, second: SeverityLow, want: SeverityLow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := Finding{Kind: KindBug, Severity: tc.first, Path: "x.go", StartLine: 10, EndLine: 12, Title: "a"}
			b := Finding{Kind: KindBug, Severity: tc.second, Path: "x.go", StartLine: 12, EndLine: 14, Title: "b"}
			out := Dedupe([]Finding{a, b})
			if len(out) != 1 {
				t.Fatalf("got %d findings", len(out))
			}
			if out[0].Severity != tc.want {
				t.Fatalf("merged severity %q want %q", out[0].Severity, tc.want)
			}
		})
	}
}

func TestDedupeSortsBySeverityRank(t *testing.T) {
	out := Dedupe([]Finding{
		{Kind: KindBug, Severity: SeverityLow, Path: "x.go", StartLine: 30, EndLine: 30},
		{Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 1, EndLine: 1},
		{Kind: KindBug, Severity: SeverityInfo, Path: "x.go", StartLine: 40, EndLine: 40},
		{Kind: KindBug, Severity: SeverityHigh, Path: "x.go", StartLine: 10, EndLine: 10},
		{Kind: KindBug, Severity: SeverityMedium, Path: "x.go", StartLine: 20, EndLine: 20},
	})
	want := []Severity{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityInfo}
	if len(out) != len(want) {
		t.Fatalf("got %d findings", len(out))
	}
	for i, severity := range want {
		if out[i].Severity != severity {
			t.Fatalf("out[%d].Severity=%q want %q (full order %#v)", i, out[i].Severity, severity, out)
		}
	}
}

func TestAnchorShrinksRangeToFirstHunk(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path: "x.go",
		Hunks: []*diff.Hunk{
			{Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 11},
				{Kind: diff.LineAdded, HeadLine: 12},
			}},
			{Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 20},
				{Kind: diff.LineAdded, HeadLine: 21},
			}},
		},
	}}}
	spanning := Finding{Path: "x.go", StartLine: 11, EndLine: 21}
	Anchor(&spanning, set)
	if !spanning.Inline || spanning.StartLine != 11 || spanning.EndLine != 12 {
		t.Fatalf("spanning range not shrunk to first hunk: %#v", spanning)
	}
	insideSecond := Finding{Path: "x.go", StartLine: 20, EndLine: 21}
	Anchor(&insideSecond, set)
	if !insideSecond.Inline || insideSecond.StartLine != 20 || insideSecond.EndLine != 21 {
		t.Fatalf("range inside second hunk changed: %#v", insideSecond)
	}
	gap := Finding{Path: "x.go", StartLine: 15, EndLine: 16}
	Anchor(&gap, set)
	if gap.Inline {
		t.Fatalf("gap range became inline: %#v", gap)
	}
}

func TestDedupeAdoptsHigherSeverityContent(t *testing.T) {
	lighter := Finding{
		Kind: KindBug, Severity: SeverityMedium, Path: "x.go", StartLine: 10, EndLine: 12,
		ID: Fingerprint(KindBug, "x.go", "extra log line"), Title: "extra log line", Scenario: "logs too much",
	}
	heavier := Finding{
		Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 12, EndLine: 14,
		ID: Fingerprint(KindBug, "x.go", "data loss on write failure"), Title: "data loss on write failure",
		Scenario: "writes silently drop user data", Example: "write fails", Fix: "check the error",
	}
	out := Dedupe([]Finding{lighter, heavier})
	if len(out) != 1 {
		t.Fatalf("got %d findings", len(out))
	}
	merged := out[0]
	if merged.Title != heavier.Title || merged.Scenario != heavier.Scenario || merged.Example != heavier.Example || merged.Fix != heavier.Fix {
		t.Fatalf("merged content not adopted from the higher severity finding: %#v", merged)
	}
	if merged.ID != heavier.ID {
		t.Fatalf("merged ID %q, want fingerprint of the adopted title %q", merged.ID, heavier.ID)
	}
	if merged.StartLine != 10 || merged.EndLine != 14 {
		t.Fatalf("merged range %d-%d, want union 10-14", merged.StartLine, merged.EndLine)
	}
}

func TestDedupeKeepsFirstContentWhenSeverityIsNotHigher(t *testing.T) {
	heavier := Finding{
		Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 10, EndLine: 12,
		ID: Fingerprint(KindBug, "x.go", "heavy"), Title: "heavy",
	}
	lighter := Finding{
		Kind: KindBug, Severity: SeverityMedium, Path: "x.go", StartLine: 12, EndLine: 14,
		ID: Fingerprint(KindBug, "x.go", "light"), Title: "light",
	}
	out := Dedupe([]Finding{heavier, lighter})
	if len(out) != 1 {
		t.Fatalf("got %d findings", len(out))
	}
	if out[0].Title != "heavy" || out[0].ID != heavier.ID {
		t.Fatalf("merged content changed without a higher rank: %#v", out[0])
	}
}

func TestBaseID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0123456789ab", "0123456789ab"},
		{"0123456789ab-2", "0123456789ab"},
		{"0123456789ab-12", "0123456789ab"},
		{"0123456789ab-", "0123456789ab-"},
		{"0123456789ab-2a", "0123456789ab-2a"},
		{"", ""},
	} {
		if got := BaseID(tc.in); got != tc.want {
			t.Errorf("BaseID(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}
