package main

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/review"
)

// Replay the published measurements without a provider or source snapshots.
// The separate audit CSV assigns a finding ID (or no hit) to each reference.
// It never changes the location matches in the archived suites.
func TestPaired368Replay(t *testing.T) {
	root := filepath.Join("..", "..", "eval", "paired-368")
	f, err := os.Open(filepath.Join(root, "audit.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 9 || !slices.Equal(rows[0], []string{"case", "reference", "base", "filter", "reason", "check"}) {
		t.Fatal("expected eight audited references for four arms")
	}
	type reference struct{ sample, id string }
	audit := map[reference][]string{}
	for _, row := range rows[1:] {
		key := reference{row[0], row[1]}
		if _, exists := audit[key]; exists {
			t.Fatalf("duplicate reference: %v", key)
		}
		audit[key] = row[2:]
	}

	experiments := []review.Experiments{{}, {ConservativeFilter: true}, {ReasoningFirst: true}, {SearchCheckpointRounds: 5}}
	var base SuiteReport
	for i, arm := range rows[0][2:] {
		suite, err := loadSuiteOrReport(filepath.Join(root, arm+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(suite.Cases) != 6 || suite.Experiments != experiments[i] ||
			suite.Model != "magpie/remote-magpie/group/deepseek-v4.1-flash" || suite.Plan != "survey" || suite.Effort != "low" {
			t.Fatalf("unexpected settings for %s", arm)
		}
		if i == 0 {
			base = suite
		}
		if err := validatePair(base, suite); err != nil {
			t.Fatalf("%s: %v", arm, err)
		}
		cmp := CompareSuites("base", arm, base, suite)
		if cmp.ComparableVerdicts != 6 || cmp.Treatment.TotalExpected != len(audit) || cmp.Treatment.KnownFalseTotal != 2 {
			t.Fatalf("%s: incomplete comparisons or denominators", arm)
		}
		var hits int
		for _, r := range suite.Cases {
			actual := map[string]bool{}
			for _, e := range r.Expected {
				if e.Matched != nil {
					actual[e.Matched.ID] = true
				}
			}
			for _, a := range r.UnmatchedActual {
				actual[a.ID] = true
			}
			for _, a := range r.KnownFalseHits {
				actual[a.ActualID] = true
			}
			if actual[""] || len(actual) != r.TotalActual {
				t.Fatalf("%s/%s: missing or repeated finding IDs", r.Case, arm)
			}
			for _, e := range r.Expected {
				key := reference{r.Case, e.ID}
				byArm, ok := audit[key]
				if !ok {
					t.Fatalf("missing audit for %v", key)
				}
				if id := byArm[i]; id != "" {
					if !actual[id] {
						t.Fatalf("%s %v: absent or reused finding %s", arm, key, id)
					}
					delete(actual, id)
					hits++
				}
			}
		}
		m := cmp.Treatment
		audited := computeEvalMetrics(hits, m.TotalExpected, m.TotalActual, 0, 0, 0, llmUsage{})
		t.Logf("%s: %d findings, %d/%d location, P/R/F1 %.2f/%.2f/%.2f%%, %d/%d audited, P/R/F1 %.2f/%.2f/%.2f%%, verdicts %d/%d, %d turns, %d checkpoints, %d ms, %d tokens",
			arm, m.TotalActual, m.MatchedExpected, m.TotalExpected, m.Precision*100, m.Recall*100, m.F1*100, hits, m.TotalExpected, audited.Precision*100, audited.Recall*100, audited.F1*100, cmp.MatchingVerdicts, cmp.ComparableVerdicts, m.TotalTurns, m.SearchCheckpoints, m.DurationMs, m.TotalTokens)
	}
}
