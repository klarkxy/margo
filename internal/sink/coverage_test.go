package sink

import (
	"encoding/json"
	"strings"
	"testing"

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
	meta := Metadata{
		Model:    "gpt-5",
		Coverage: store.CloneCoverageSummary(cov),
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
