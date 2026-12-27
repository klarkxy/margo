package api

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestDraftResponseGuardsLegacyApprovalWithoutChangingReceipt(t *testing.T) {
	original := store.Draft{ID: "old", Posting: true,
		Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Original."},
		Coverage:   &store.CoverageSummary{Status: store.CoverageFailed},
		Posted:     &store.PostRecord{ReviewID: 123, Verdict: finding.AssessmentApproved},
	}
	raw, err := json.Marshal(draftForAPI(original))
	if err != nil {
		t.Fatal(err)
	}
	var wire draftResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	legacy := draftResponse{Draft: original, Posting: true}
	for _, d := range []store.Draft{wire.Draft, legacy.toDraft()} {
		if d.Assessment == nil || d.Assessment.Verdict != finding.AssessmentNeedsDecision || d.Assessment.Summary != "Original." ||
			d.Posted == nil || d.Posted.Verdict != finding.AssessmentApproved || d.Posted.ReviewID != 123 {
			t.Fatalf("bad draft assessment or altered receipt: %+v", d)
		}
	}
	if !wire.Posting || !legacy.toDraft().Posting || original.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatal("posting status lost or stored assessment mutated")
	}
}
