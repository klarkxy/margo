package api

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestDraftResponseGuardsLegacyApprovalWithoutChangingReceipt(t *testing.T) {
	original := store.Draft{ID: "old", Posting: true, PreviouslyPosted: []string{"f1"},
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
	if got := wire.toDraft().PreviouslyPosted; len(got) != 1 || got[0] != "f1" {
		t.Fatalf("previously posted finding lost in draft response: %v", got)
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

func TestLegacyDraftFailuresWithoutCoverage(t *testing.T) {
	for _, d := range []store.Draft{
		{Rechecks: []finding.Recheck{{ID: "old", ExecutionFailed: true}}},
		{IncompleteDirections: []string{"missing"}},
		{Excluded: []store.DraftExcluded{{Path: "failed.go", Reason: diff.ExclusionTimedOut}}},
	} {
		d.Assessment = &finding.Assessment{Verdict: finding.AssessmentApproved}
		d.Posted = &store.PostRecord{ReviewID: 23, Verdict: finding.AssessmentApproved}
		for _, got := range []store.Draft{draftForAPI(d).Draft, (draftResponse{Draft: d}).toDraft()} {
			if got.Assessment.Verdict != finding.AssessmentNeedsDecision || got.Posted.Verdict != finding.AssessmentApproved || d.Assessment.Verdict != finding.AssessmentApproved {
				t.Errorf("inconsistent assessment or mutated receipt: %+v", got)
			}
		}
	}
}

func TestDraftReportKeepsExplicitExclusionsAndStricterVerdicts(t *testing.T) {
	for _, d := range []store.Draft{
		{Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved}, Excluded: []store.DraftExcluded{{Path: "generated.go", Reason: diff.ExclusionGenerated}}},
		{Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved}, PendingRechecks: []string{"queued"}},
		{Assessment: &finding.Assessment{Verdict: finding.AssessmentChangesRequested}, IncompleteDirections: []string{"lost"}},
		{Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision}, RecheckApprovalWithheld: true},
		{IncompleteDirections: []string{"lost"}},
	} {
		out := draftForAPI(d).Draft
		if out.Assessment != d.Assessment || out.RecheckApprovalWithheld {
			t.Errorf("unexpected report: %+v", out)
		}
	}
}

func TestDraftReportOmitsPrivateRecoveryState(t *testing.T) {
	d := store.Draft{
		RecheckApprovalWithheld: true,
		PublishIntent:           &store.PublishIntent{ID: "intent", PartReviewIDs: []int64{98}, PendingReviewIDs: []int64{101}},
		Posted:                  &store.PostRecord{ReviewID: 99, PendingReviewIDs: []int64{102}},
	}
	got := draftForAPI(d).Draft
	if got.RecheckApprovalWithheld || got.PublishIntent.ID != "intent" || got.PublishIntent.PartReviewIDs != nil || got.PublishIntent.PendingReviewIDs != nil ||
		len(got.Posted.PendingReviewIDs) != 1 || got.Posted.PendingReviewIDs[0] != 102 || len(d.PublishIntent.PartReviewIDs) != 1 || len(d.PublishIntent.PendingReviewIDs) != 1 || !d.RecheckApprovalWithheld {
		t.Fatalf("changed receipt, leaked private state or mutated draft: %+v", got)
	}
}
