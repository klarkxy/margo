package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestFailedRecheckCannotApproveOrAnnounceResolution(t *testing.T) {
	for _, status := range []string{finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted} {
		d := store.Draft{Language: "en", Rechecks: []finding.Recheck{{
			ID: "f1", Title: "invalid resolution", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Status: status, ExecutionFailed: true,
		}}}
		if !d.IsIncomplete() || !d.BlocksAutoPost() || Verdict(d, nil) != VerdictNeedsDecision {
			t.Fatalf("failed %s did not block approval", status)
		}
		body, _, _, _ := GitHubReview(d, nil, nil)
		preview := DraftPreview(d, nil, map[string]int64{"f1": 100})
		if strings.Contains(body, "invalid resolution") || strings.Contains(preview, "invalid resolution") {
			t.Fatalf("published an invalid %s decision: %s / %s", status, body, preview)
		}
		d.Posted = &store.PostRecord{Verdict: VerdictApproved}
		if Verdict(d, nil) == VerdictApproved {
			t.Fatal("historical verdict bypassed failed recheck")
		}
	}
	pending := store.Draft{PendingRechecks: []string{"f1"}}
	if !pending.BlocksAutoPost() || Verdict(pending, nil) == VerdictApproved {
		t.Fatal("pending recheck bypassed gate")
	}
	checked := store.Draft{Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear, Kind: finding.KindInvestigate, Severity: finding.SeverityInfo}}}
	if checked.IsIncomplete() || checked.BlocksAutoPost() || Verdict(checked, nil) != VerdictApproved {
		t.Fatal("explicit low-risk unclear treated as execution failure")
	}
}
