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
