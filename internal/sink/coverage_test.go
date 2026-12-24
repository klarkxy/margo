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

func TestGitHubReviewAndVerdictOmitInternalCoverageSummary(t *testing.T) {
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

	if got := Verdict(partialDraft, nil); got != VerdictApproved {
		t.Fatalf("Verdict(partialDraft) = %q, want %q", got, VerdictApproved)
	}
	failedCovDraft := partialDraft
	failedCov := *partialDraft.Coverage
	failedCov.Status = store.CoverageFailed
	failedCov.CompletedFiles = 0
	failedCovDraft.Coverage = &failedCov
	if got := Verdict(failedCovDraft, nil); got != VerdictNeedsDecision {
		t.Fatalf("Verdict(failedCovDraft) = %q, want %q", got, VerdictNeedsDecision)
	}

	body, _, _, _ := GitHubReview(partialDraft, nil, nil)
	if !strings.Contains(body, "Review: approved") {
		t.Fatalf("GitHubReview body missing approved verdict:\n%s", body)
	}
	for _, forbidden := range []string{"Coverage:", "## Unreviewed files", "internal/slow.go", "id_rsa", "timeout", "Margo", "claude-sonnet-4-5"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("GitHubReview body leaked %q:\n%s", forbidden, body)
		}
	}

	zhDraft := partialDraft
	zhDraft.Language = "zh"
	zhBody, _, _, _ := GitHubReview(zhDraft, nil, nil)
	for _, forbidden := range []string{"审查覆盖率", "未完整审查的文件", "internal/slow.go", "Margo"} {
		if strings.Contains(zhBody, forbidden) {
			t.Fatalf("zh GitHubReview body leaked %q:\n%s", forbidden, zhBody)
		}
	}
}

func TestSinkKeepsLocalCoverageAndHidesItFromGitHubReview(t *testing.T) {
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
	if got := Verdict(d, nil); got != VerdictApproved {
		t.Fatalf("Verdict = %q, want approved", got)
	}
	body, _, _, _ := GitHubReview(d, nil, nil)
	for _, forbidden := range []string{"## Unreviewed files", "## Incomplete directions", "2. concurrency", "Coverage:", "gpt-5", "Margo"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("GitHubReview leaked %q:\n%s", forbidden, body)
		}
	}
	md := Markdown(nil, Metadata{Model: "gpt-5", Coverage: surveyOnlyCov})
	if !strings.Contains(md, "## Incomplete directions") || !strings.Contains(md, "- 2. concurrency") {
		t.Fatalf("missing unified Incomplete directions in Markdown:\n%s", md)
	}
	term := CoverageTerminal(surveyOnlyCov)
	if !strings.Contains(term, "Incomplete directions:") || !strings.Contains(term, "- 2. concurrency") {
		t.Fatalf("missing Incomplete directions in CoverageTerminal:\n%s", term)
	}

	// Local Markdown and CoverageTerminal continue to deduplicate excluded vs coverage.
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
	for _, forbidden := range []string{"## Files not reviewed", "go.sum", "z.go", "Coverage:"} {
		if strings.Contains(ghBody, forbidden) {
			t.Fatalf("GitHubReview leaked %q:\n%s", forbidden, ghBody)
		}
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

	skipCov := &store.CoverageSummary{
		Status:          store.CoveragePartial,
		Mode:            "groups",
		SelectedFiles:   2,
		CompletedFiles:  1,
		SkippedFiles:    1,
		UnreviewedFiles: []string{"extra.go"},
		SkipReasons:     map[string]string{"extra.go": "group limit"},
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
