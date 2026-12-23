package sink

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/store"
)

func TestCoverageInJSONMarkdownAndTerminal(t *testing.T) {
	cov := &store.CoverageSummary{
		Status:          store.CoveragePartial,
		Mode:            "groups",
		SelectedFiles:   3,
		CompletedFiles:  1,
		ReusedFiles:     1,
		FailedFiles:     1,
		UnreviewedFiles: []string{"pkg/worker.go", ".env"},
		Failures: []store.CoverageFailure{
			{Path: "pkg/worker.go", Classification: store.FailureTimeout, Reason: "timed out"},
			{Path: ".env", Classification: store.FailureTimeout, Reason: "secret"},
		},
	}
	// Pass unsanitized cov directly to verify JSON marshaling itself strips sensitive paths.
	meta := Metadata{
		Model:    "gpt-5",
		Coverage: cov,
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	jsonText := string(raw)
	for _, want := range []string{`"coverage"`, `"status":"partial"`, `"selected_files":3`, `"completed_files":1`, `"reused_files":1`, `"unreviewed_files":["pkg/worker.go"]`, `"classification":"timeout"`} {
		if !strings.Contains(jsonText, want) {
			t.Fatalf("JSON missing %s:\n%s", want, jsonText)
		}
	}
	if strings.Contains(jsonText, ".env") {
		t.Fatalf("sensitive path leaked in Metadata JSON:\n%s", jsonText)
	}

	md := Markdown(nil, meta)
	for _, want := range []string{"Coverage: `partial` (2/3 files, 1 reused)", "## Coverage", "`pkg/worker.go` (`timeout`)"} {
		if !strings.Contains(md, want) {
			t.Fatalf("Markdown missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, ".env") {
		t.Fatalf("sensitive path leaked in Markdown:\n%s", md)
	}

	term := CoverageTerminal(cov)
	for _, want := range []string{"Coverage: partial (2/3 files, 1 reused)", "Unreviewed files:", "- pkg/worker.go (timeout)"} {
		if !strings.Contains(term, want) {
			t.Fatalf("CoverageTerminal missing %q:\n%s", want, term)
		}
	}
	if strings.Contains(term, ".env") {
		t.Fatalf("sensitive path leaked in CoverageTerminal:\n%s", term)
	}
}

func TestGitHubReviewAndVerdictReflectCoverageSummary(t *testing.T) {
	partialDraft := store.Draft{
		Owner:    "o",
		Repo:     "r",
		Number:   42,
		HeadSHA:  "abcdef1234567",
		Model:    "claude-sonnet-4-5",
		Language: "en",
		Coverage: &store.CoverageSummary{
			Status:          store.CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   3,
			CompletedFiles:  2,
			FailedFiles:     1,
			UnreviewedFiles: []string{"internal/slow.go", "secrets/id_rsa"},
			Failures: []store.CoverageFailure{
				{Path: "internal/slow.go", Classification: store.FailureTimeout, Reason: "timed out"},
				{Path: "secrets/id_rsa", Classification: store.FailureTimeout, Reason: "secret"},
			},
		},
	}

	if got := Verdict(partialDraft, nil); got != VerdictNeedsDecision {
		t.Fatalf("Verdict(partialDraft) = %q, want %q", got, VerdictNeedsDecision)
	}

	body, _, _, _ := GitHubReview(partialDraft, nil, nil)
	for _, want := range []string{"Review: needs-decision", "Coverage: `partial` (2/3 files)", "## Unreviewed files", "`internal/slow.go` (`timeout`)"} {
		if !strings.Contains(body, want) {
			t.Fatalf("GitHubReview body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "id_rsa") {
		t.Fatalf("sensitive path leaked into GitHubReview body:\n%s", body)
	}

	zhDraft := partialDraft
	zhDraft.Language = "zh"
	zhBody, _, _, _ := GitHubReview(zhDraft, nil, nil)
	for _, want := range []string{"审查覆盖率: `partial` (2/3 个文件)", "## 未完整审查的文件", "`internal/slow.go` (`timeout`)"} {
		if !strings.Contains(zhBody, want) {
			t.Fatalf("zh GitHubReview body missing %q:\n%s", want, zhBody)
		}
	}

	completeDraft := store.Draft{
		Owner:    "o",
		Repo:     "r",
		Number:   42,
		HeadSHA:  "abcdef1234567",
		Model:    "claude-sonnet-4-5",
		Language: "en",
		Coverage: &store.CoverageSummary{
			Status:         store.CoverageComplete,
			Mode:           "groups",
			SelectedFiles:  2,
			CompletedFiles: 2,
		},
	}
	if got := Verdict(completeDraft, nil); got != VerdictApproved {
		t.Fatalf("Verdict(completeDraft) = %q, want %q", got, VerdictApproved)
	}
	completeBody, _, _, _ := GitHubReview(completeDraft, nil, nil)
	if !strings.Contains(completeBody, "Coverage: `complete` (2/2 files)") {
		t.Fatalf("complete GitHubReview missing coverage line:\n%s", completeBody)
	}
	if strings.Contains(completeBody, "## Unreviewed files") {
		t.Fatalf("complete GitHubReview should not include Unreviewed files section:\n%s", completeBody)
	}
}

func TestSinkDeduplicatesExcludedAndUnifiesCoverageDirections(t *testing.T) {
	// Finding #14: Coverage.IncompleteDirections populated while legacy IncompleteDirections is empty,
	// with no UnreviewedFiles and no RunFailure -> must NOT render empty "## Unreviewed files" heading,
	// and MUST render "## Incomplete directions" and VerdictNeedsDecision.
	surveyOnlyCov := &store.CoverageSummary{
		Status:               store.CoveragePartial,
		Mode:                 "survey",
		SelectedFiles:        2,
		CompletedFiles:       0,
		SelectedDirections:   2,
		CompletedDirections:  1,
		FailedDirections:     1,
		IncompleteDirections: []string{"2. concurrency"},
	}
	d := store.Draft{
		Owner:    "o",
		Repo:     "r",
		Number:   7,
		HeadSHA:  "abcdef1234567",
		Model:    "gpt-5",
		Language: "en",
		Coverage: surveyOnlyCov,
	}
	if got := Verdict(d, nil); got != VerdictNeedsDecision {
		t.Fatalf("Verdict = %q, want needs-decision", got)
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	if strings.Contains(body, "## Unreviewed files") {
		t.Fatalf("must not render empty Unreviewed files heading:\n%s", body)
	}
	if !strings.Contains(body, "## Incomplete directions") || !strings.Contains(body, "- 2. concurrency") {
		t.Fatalf("missing unified Incomplete directions in GitHubReview:\n%s", body)
	}
	md := Markdown(nil, Metadata{Model: "gpt-5", Coverage: surveyOnlyCov})
	if !strings.Contains(md, "## Incomplete directions") || !strings.Contains(md, "- 2. concurrency") {
		t.Fatalf("missing unified Incomplete directions in Markdown:\n%s", md)
	}
	term := CoverageTerminal(surveyOnlyCov)
	if !strings.Contains(term, "Incomplete directions:") || !strings.Contains(term, "- 2. concurrency") {
		t.Fatalf("missing Incomplete directions in CoverageTerminal:\n%s", term)
	}

	// Finding #15: Failed file present in both Coverage.UnreviewedFiles and Excluded must not appear twice;
	// non-selected pre-dispatch exclusions (e.g. lockfile) remain in Not reviewed.
	dedupDraft := store.Draft{
		Owner:    "o",
		Repo:     "r",
		Number:   8,
		HeadSHA:  "abcdef1234567",
		Model:    "gpt-5",
		Language: "en",
		Excluded: []store.DraftExcluded{
			{Path: "z.go", Reason: diff.ExclusionTimedOut},
			{Path: "go.sum", Reason: "lockfile"},
		},
		Coverage: &store.CoverageSummary{
			Status:          store.CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   2,
			CompletedFiles:  1,
			FailedFiles:     1,
			UnreviewedFiles: []string{"z.go"},
			Failures:        []store.CoverageFailure{{Path: "z.go", Classification: store.FailureTimeout}},
		},
	}
	ghBody, _, _, _ := GitHubReview(dedupDraft, nil, nil)
	if strings.Count(ghBody, "`z.go`") != 1 {
		t.Fatalf("expected z.go once in GitHubReview, got:\n%s", ghBody)
	}
	if !strings.Contains(ghBody, "## Files not reviewed") || !strings.Contains(ghBody, "`go.sum`: lockfile") {
		t.Fatalf("expected go.sum in Files not reviewed:\n%s", ghBody)
	}

	mdDedup := Markdown(nil, Metadata{
		Model: "gpt-5",
		Excluded: []ExcludedFile{
			{Path: "z.go", Reason: diff.ExclusionTimedOut},
			{Path: "go.sum", Reason: "lockfile"},
		},
		Coverage: dedupDraft.Coverage,
	})
	if strings.Count(mdDedup, "`z.go`") != 1 {
		t.Fatalf("expected z.go once in Markdown, got:\n%s", mdDedup)
	}
	if !strings.Contains(mdDedup, "## Not reviewed") || !strings.Contains(mdDedup, "`go.sum`: lockfile") {
		t.Fatalf("expected go.sum in Markdown Not reviewed:\n%s", mdDedup)
	}

	// Finding #3: group-limit skip reason is preserved in Unreviewed files and not duplicated in Excluded.
	skipCov := &store.CoverageSummary{
		Status:          store.CoveragePartial,
		Mode:            "groups",
		SelectedFiles:   2,
		CompletedFiles:  1,
		SkippedFiles:    1,
		UnreviewedFiles: []string{"extra.go"},
		SkipReasons:     map[string]string{"extra.go": "group limit"},
	}
	skipDraft := store.Draft{
		Owner:    "o",
		Repo:     "r",
		Number:   9,
		HeadSHA:  "abcdef1234567",
		Model:    "gpt-5",
		Language: "en",
		Excluded: []store.DraftExcluded{
			{Path: "extra.go", Reason: diff.ExclusionGroupLimit},
			{Path: "go.sum", Reason: "lockfile"},
		},
		Coverage: skipCov,
	}
	skipGH, _, _, _ := GitHubReview(skipDraft, nil, nil)
	if !strings.Contains(skipGH, "`extra.go` (`group limit`)") || strings.Count(skipGH, "`extra.go`") != 1 {
		t.Fatalf("expected extra.go once with group limit reason in GitHubReview:\n%s", skipGH)
	}
	skipMD := Markdown(nil, Metadata{
		Model:    "gpt-5",
		Excluded: []ExcludedFile{{Path: "extra.go", Reason: diff.ExclusionGroupLimit}, {Path: "go.sum", Reason: "lockfile"}},
		Coverage: skipCov,
	})
	if !strings.Contains(skipMD, "`extra.go` (`group limit`)") || strings.Count(skipMD, "`extra.go`") != 1 {
		t.Fatalf("expected extra.go once with group limit reason in Markdown:\n%s", skipMD)
	}
	skipTerm := CoverageTerminal(skipCov)
	if !strings.Contains(skipTerm, "- extra.go (group limit)") {
		t.Fatalf("expected group limit reason in CoverageTerminal:\n%s", skipTerm)
	}
}
