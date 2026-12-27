package store

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestDraftCoverageRoundTripAndIncomplete(t *testing.T) {
	partial := Draft{
		ID: "d-partial",
		Coverage: &CoverageSummary{
			Status:          CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   3,
			CompletedFiles:  2,
			FailedFiles:     1,
			UnreviewedFiles: []string{"pkg/c.go", ".env"},
			Failures: []CoverageFailure{
				{Path: "pkg/c.go", Classification: FailureTimeout, Reason: "timed out"},
				{Path: ".env", Classification: FailureTimeout, Reason: "should be stripped"},
			},
		},
	}
	if !partial.IsIncomplete() {
		t.Fatal("partial coverage draft must report IsIncomplete() == true")
	}
	if failed := partial.FailedPaths(); !slices.Equal(failed, []string{"pkg/c.go"}) {
		t.Fatalf("FailedPaths() = %v, want [pkg/c.go] without sensitive path", failed)
	}

	sum := SummarizeDraft(partial, false)
	if !sum.Incomplete || sum.CoverageStatus != CoveragePartial || sum.Coverage == nil {
		t.Fatalf("unexpected DraftSummary: %+v", sum)
	}
	if !slices.Equal(sum.Coverage.UnreviewedFiles, []string{"pkg/c.go"}) {
		t.Fatalf("DraftSummary leaked or missed unreviewed files: %v", sum.Coverage.UnreviewedFiles)
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if strings.Contains(string(raw), ".env") {
		t.Fatalf("sensitive path leaked into DraftSummary JSON: %s", raw)
	}

	var decoded DraftSummary
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if decoded.CoverageStatus != CoveragePartial || decoded.Coverage == nil || decoded.Coverage.SelectedFiles != 3 || decoded.Coverage.CompletedFiles != 2 {
		t.Fatalf("round-trip decoded summary = %+v", decoded)
	}

	failedDraft := Draft{
		ID: "d-failed",
		Coverage: &CoverageSummary{
			Status:        CoverageFailed,
			SelectedFiles: 2,
			FailedFiles:   2,
			RunFailure:    &RunFailure{Classification: FailureCancelled, Reason: "context canceled"},
		},
	}
	if !failedDraft.IsIncomplete() {
		t.Fatal("failed coverage draft must report IsIncomplete() == true")
	}

	completeDraft := Draft{
		ID: "d-complete",
		Coverage: &CoverageSummary{
			Status:         CoverageComplete,
			SelectedFiles:  2,
			CompletedFiles: 1,
			ReusedFiles:    1,
		},
	}
	if completeDraft.IsIncomplete() {
		t.Fatal("complete coverage draft must not report IsIncomplete()")
	}

	skippedDraft := Draft{
		ID: "d-skipped",
		Coverage: &CoverageSummary{
			Status:        CoverageSkipped,
			SelectedFiles: 0,
		},
	}
	if skippedDraft.IsIncomplete() {
		t.Fatal("skipped coverage draft must not report IsIncomplete()")
	}
}

func TestCoverageSummarySanitizedStripsSensitivePaths(t *testing.T) {
	in := &CoverageSummary{
		Status:          CoveragePartial,
		SelectedFiles:   4,
		CompletedFiles:  1,
		FailedFiles:     3,
		UnreviewedFiles: []string{"z.go", ".env", "keys/id_rsa", "certs/tls.key", "a.go", "a.go"},
		Failures: []CoverageFailure{
			{Path: ".npmrc", Classification: FailureProvider, Reason: "bad"},
			{Path: "a.go", Classification: FailureTimeout, Reason: "timed out"},
			{Direction: "2. concurrency", Classification: FailureTimeout, Reason: "timed out"},
		},
	}
	got := in.Sanitized()
	if !slices.Equal(got.UnreviewedFiles, []string{"a.go", "z.go"}) {
		t.Fatalf("UnreviewedFiles = %v, want [a.go z.go]", got.UnreviewedFiles)
	}
	if len(got.Failures) != 2 || got.Failures[0].Path != "a.go" || got.Failures[1].Direction != "2. concurrency" {
		t.Fatalf("Failures = %+v, want only non-sensitive file and direction failures", got.Failures)
	}
}

func TestDraftFailedPathsIncludesSurveyUnreviewedFiles(t *testing.T) {
	d := Draft{
		ID: "d-survey-partial",
		Coverage: &CoverageSummary{
			Status:               CoveragePartial,
			Mode:                 "survey",
			SelectedFiles:        2,
			FailedFiles:          2,
			SelectedDirections:   2,
			CompletedDirections:  1,
			FailedDirections:     1,
			IncompleteDirections: []string{"2. errors"},
			UnreviewedFiles:      []string{"a.go", "b.go", ".env"},
		},
	}
	if got := d.FailedPaths(); !slices.Equal(got, []string{"a.go", "b.go"}) {
		t.Fatalf("survey Draft.FailedPaths() = %v, want [a.go b.go]", got)
	}
}

func TestDraftGroupLimitOnlySkipIsNotIncompleteOrFailedPath(t *testing.T) {
	// Finding #2: scope-only group-limit skip produces CoveragePartial for visibility
	// without setting Draft.IsIncomplete() or Draft.FailedPaths() (preserving auto-post).
	d := Draft{
		ID: "d-group-limit",
		Coverage: &CoverageSummary{
			Status:          CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   2,
			CompletedFiles:  1,
			SkippedFiles:    1,
			UnreviewedFiles: []string{"extra.go"},
			SkipReasons:     map[string]string{"extra.go": "group limit"},
		},
	}
	if d.IsIncomplete() {
		t.Fatal("scope-only group limit skip must not set Draft.IsIncomplete()")
	}
	if d.BlocksAutoPost() {
		t.Fatal("an accounted scope-only skip must not block auto-post")
	}
	if failed := d.FailedPaths(); len(failed) != 0 {
		t.Fatalf("scope-only group limit skip must not appear in FailedPaths(), got %v", failed)
	}
	sum := SummarizeDraft(d, false)
	if sum.Incomplete || sum.CoverageStatus != CoveragePartial {
		t.Fatalf("unexpected DraftSummary: %+v", sum)
	}
}

func TestBlocksAutoPost(t *testing.T) {
	for _, d := range []Draft{
		{Coverage: &CoverageSummary{Status: CoverageFailed}},
		{Coverage: &CoverageSummary{Status: CoveragePartial}},
		{Coverage: &CoverageSummary{Status: CoveragePartial, FailedDirections: 1}},
		{Coverage: &CoverageSummary{Status: CoveragePartial, SelectedFiles: 3, CompletedFiles: 1, SkippedFiles: 1}},
		{Coverage: &CoverageSummary{Status: CoveragePartial, SelectedFiles: 2, CompletedFiles: 1, SkippedFiles: 1, SelectedDirections: 2, CompletedDirections: 1}},
		{Coverage: &CoverageSummary{Status: CoverageComplete, RunFailure: &RunFailure{Classification: FailureTimeout}}},
		{IncompleteDirections: []string{"1. slow"}},
		{Excluded: []DraftExcluded{{Path: "a.go", Reason: "timed out"}}},
	} {
		if !d.BlocksAutoPost() {
			t.Fatalf("incomplete draft must remain local: %+v", d)
		}
	}
}

func TestReportAssessmentOnlyWithholdsIncompleteApproval(t *testing.T) {
	for _, tc := range []struct {
		coverage   *CoverageSummary
		from, want string
	}{
		{nil, "approved", "approved"},
		{&CoverageSummary{Status: CoverageComplete}, "approved", "approved"},
		{&CoverageSummary{Status: CoverageSkipped}, "approved", "approved"},
		{&CoverageSummary{Status: CoverageFailed}, " APPROVED ", "needs-decision"},
		{&CoverageSummary{Status: CoveragePartial}, "approved", "needs-decision"},
		{&CoverageSummary{Status: CoverageFailed}, "needs-decision", "needs-decision"},
		{&CoverageSummary{Status: CoveragePartial}, "changes-requested", "changes-requested"},
		{&CoverageSummary{Status: CoverageFailed}, "changes-requested", "changes-requested"},
		{&CoverageSummary{Status: CoveragePartial}, "", ""},
	} {
		a := finding.Assessment{Verdict: tc.from, Summary: "Summary", Direction: "Direction"}
		want := a
		want.Verdict = tc.want
		got := tc.coverage.ReportAssessment(&a)
		if got == nil || *got != want || a.Verdict != tc.from || tc.coverage.ReportAssessment(nil) != nil {
			t.Errorf("coverage=%+v input=%+v output=%+v want=%+v", tc.coverage, a, got, want)
		}
	}
}
