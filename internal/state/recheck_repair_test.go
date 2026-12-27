package state

import (
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestRecheckRepairCannotClearOtherFailures(t *testing.T) {
	for _, mode := range []string{"all-bound", "unbound", "other-run", "direction", "file", "legacy", "timed-out-path", "wrong-target"} {
		t.Run(mode, func(t *testing.T) {
			d := bookTestDraft()
			d.ID = "review"
			d.Assessment = &finding.Assessment{Verdict: finding.AssessmentNeedsDecision}
			d.RecheckApprovalWithheld = true
			d.Warnings = []string{store.RecheckIncompleteWarning, "recheck stopped at budget limit before completing; review coverage may be incomplete.", "other warning"}
			d.Coverage = &store.CoverageSummary{Status: store.CoverageFailed, SelectedFiles: 1, CompletedFiles: 1, SelectedDirections: 2, CompletedDirections: 1, ReusedDirections: 1,
				RunFailure: &store.RunFailure{Classification: store.FailureFormat, RecheckOnly: true}}
			d.PendingRechecks = []string{"a", "b"}
			d.Rechecks = []finding.Recheck{{ID: "a", ExecutionFailed: true}, {ID: "b", ExecutionFailed: true}}
			switch mode {
			case "unbound":
				d.PendingRechecks = []string{"a"}
			case "other-run":
				d.Coverage.RunFailure = &store.RunFailure{Classification: store.FailureTimeout}
			case "direction":
				d.Coverage.FailedDirections = 1
			case "file":
				d.Coverage.FailedFiles = 1
			case "legacy":
				d.IncompleteDirections = []string{"other"}
			case "timed-out-path":
				d.Excluded = []store.DraftExcluded{{Path: "a.go", Reason: "timed out"}}
			case "wrong-target":
				d.PendingRechecks = []string{"other"}
			}
			if got := d.CanWaitForRechecks(); got != (mode == "all-bound") || !d.BlocksAutoPost() || d.Coverage.RunFailure == nil {
				t.Fatal("incorrect hold", got, d)
			}
			doc := PRDoc{Drafts: []store.Draft{d}}
			doc.Drafts[0].Status = store.DraftOpen
			fix := func(id string) {
				doc.completeDraftRecheck(recheckHandoff{DraftID: d.ID, Head: d.HeadSHA}, finding.Recheck{ID: id, Status: finding.RecheckOpen}, nil)
			}
			fix("a")
			if !doc.Drafts[0].BlocksAutoPost() || doc.Drafts[0].Coverage.RunFailure == nil {
				t.Fatal("first decision cleared remaining failure")
			}
			fix("b")
			fix("other")
			got := doc.Drafts[0]
			if (got.Assessment.Verdict == finding.AssessmentApproved) != (mode == "all-bound") ||
				got.RecheckApprovalWithheld != (mode != "all-bound") || d.Assessment.Verdict != finding.AssessmentNeedsDecision {
				t.Fatalf("wrong restoration or shared assessment mutated: %+v original=%+v", got.Assessment, d.Assessment)
			}
			if len(d.Warnings) != 3 || d.Warnings[0] != store.RecheckIncompleteWarning ||
				(mode == "all-bound" && (len(got.Warnings) != 1 || got.Warnings[0] != "other warning")) ||
				(mode != "all-bound" && len(got.Warnings) != 3) {
				t.Fatalf("wrong warning cleanup: original=%v draft=%v", d.Warnings, got.Warnings)
			}
			if got.BlocksAutoPost() != (mode != "all-bound") || (got.Coverage.RunFailure == nil) != (mode == "all-bound") || d.Coverage.RunFailure == nil {
				t.Fatalf("wrong final gate or original history mutated: %+v", got)
			}
		})
	}
}

func TestRecheckRepairKeepsIndependentVerdict(t *testing.T) {
	for _, verdict := range []string{finding.AssessmentNeedsDecision, finding.AssessmentChangesRequested} {
		d := store.Draft{
			Assessment: &finding.Assessment{Verdict: verdict},
			Coverage:   &store.CoverageSummary{Status: store.CoverageFailed, RunFailure: &store.RunFailure{RecheckOnly: true}},
		}
		d.ClearRecheckFailure()
		if d.Assessment.Verdict != verdict || d.Coverage.Status != store.CoverageSkipped {
			t.Fatalf("changed independent verdict or missed repair: %+v", d)
		}
	}
}
