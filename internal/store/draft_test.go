package store

import (
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
)

func TestSummarizeDraftIncomplete(t *testing.T) {
	incomplete := Draft{ID: "d-incomplete", IncompleteDirections: []string{"2. concurrency"}}
	if sum := SummarizeDraft(incomplete, false); !sum.Incomplete {
		t.Fatal("SummarizeDraft did not mark a draft with incomplete directions as incomplete")
	}
	complete := Draft{
		ID:       "d-complete",
		Findings: []finding.Finding{{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityMedium}},
		Excluded: []DraftExcluded{{Path: "big.lock", Reason: diff.ExclusionSizeLimit}},
	}
	if sum := SummarizeDraft(complete, false); sum.Incomplete {
		t.Fatal("SummarizeDraft marked a complete draft as incomplete")
	}
}

func TestDraftIsIncomplete(t *testing.T) {
	complete := Draft{
		ID:       "d-complete",
		Findings: []finding.Finding{{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityMedium}},
		Excluded: []DraftExcluded{
			{Path: "big.lock", Reason: diff.ExclusionSizeLimit},
			{Path: "extra.go", Reason: diff.ExclusionGroupLimit},
		},
	}
	if complete.IsIncomplete() {
		t.Fatal("budget-excluded draft without failed or timed-out agents must not be marked incomplete")
	}

	cases := []struct {
		name  string
		draft Draft
	}{
		{
			name:  "incomplete directions",
			draft: Draft{IncompleteDirections: []string{"2. concurrency"}},
		},
		{
			name:  "agent failed exclusion",
			draft: Draft{Excluded: []DraftExcluded{{Path: "x.go", Reason: diff.ExclusionAgentFailed}}},
		},
		{
			name:  "timed out exclusion",
			draft: Draft{Excluded: []DraftExcluded{{Path: "y.go", Reason: diff.ExclusionTimedOut}}},
		},
	}
	for _, tc := range cases {
		if !tc.draft.IsIncomplete() {
			t.Fatalf("%s: expected IsIncomplete() == true", tc.name)
		}
	}
}
