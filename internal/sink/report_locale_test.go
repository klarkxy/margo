package sink

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type localizedReviewRecorder struct {
	requests []gh.ReviewRequest
}

func (r *localizedReviewRecorder) CreateReview(_ context.Context, _, _ string, _ int, req gh.ReviewRequest) (gh.ReviewResult, error) {
	r.requests = append(r.requests, req)
	return gh.ReviewResult{}, nil
}

func TestLocalizedGitHubPublishRetainsMarkers(t *testing.T) {
	for _, tc := range []struct{ lang, verdict, preview string }{
		{"zh", "## 🔴 建议修改后再合入", "行内评论:"},
		{"ja", "## 🔴 修正後のマージを推奨", "インラインコメント:"},
		{"en", "Review: changes-requested", "Inline comments:"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			draft := githubDraft(tc.lang)
			drop := map[string]bool{"fdropped": true}
			body, comments, _, _ := GitHubReview(draft, drop, nil)
			preview := DraftPreview(draft, drop, nil)
			if !strings.Contains(preview, tc.preview) || !strings.Contains(preview, body) || !strings.Contains(body, tc.verdict) {
				t.Fatalf("unexpected localized preview:\n%s", preview)
			}
			primary, part := PublishMarker("pub123"), PublishPartMarker("pub123")
			recorder := &localizedReviewRecorder{}
			if _, err := PublishGitHubReview(t.Context(), recorder, PublishOptions{Draft: draft, Drop: drop, BatchSize: 1, BodySuffix: primary, PartBodySuffix: part}); err != nil {
				t.Fatal(err)
			}
			if len(recorder.requests) != 2 || recorder.requests[0].Body != part || recorder.requests[1].Body != strings.TrimSpace(body)+"\n\n"+primary {
				t.Fatalf("unexpected publication bodies: %+v", recorder.requests)
			}
			for i, wantID := range []string{"fmulti", "fsingle"} {
				req := recorder.requests[i]
				if req.CommitID != draft.HeadSHA || !slices.Equal(req.Comments, comments[i:i+1]) {
					t.Fatalf("request %d changed head or inline comments: %+v", i, req)
				}
				if id, ok := ParseFindingMetadata(req.Comments[0].Body); !ok || id != wantID {
					t.Fatalf("finding marker parsed as (%q, %t), want %q", id, ok, wantID)
				}
			}
			published := recorder.requests[1].Body
			if !strings.HasPrefix(published, "Review: changes-requested\nReviewer: [Margo](https://github.com/klarkxy/margo) @ `abcdef1`\n<!-- margo {\"head\":\"abcdef1234567890\"} -->\n") || !slices.Equal(ParseBodyFindingIDs(published), []string{"fbody"}) {
				t.Fatalf("primary markers or verdict changed:\n%s", published)
			}
		})
	}
}

func TestReportLanguageFallsBackToLegacyEnglish(t *testing.T) {
	draft := githubDraft("en")
	preview := DraftPreview(draft, nil, nil)
	for _, language := range []ReportLanguage{"", "unrecognized"} {
		draft.Language = string(language)
		if got := DraftPreview(draft, nil, nil); got != preview {
			t.Errorf("DraftPreview changed in fallback language %q:\n%s", language, got)
		}
		if got := language.Terminal(nil, false); got != "No findings.\n" {
			t.Errorf("Terminal fallback for %q = %q", language, got)
		}
		if got := language.Markdown(nil, Metadata{Model: "model"}); got != "# Margo review\n\nModel: `model`  \n\nNo findings.\n" {
			t.Errorf("Markdown fallback for %q = %q", language, got)
		}
	}
}

func TestLocalizedFindingContentAndCoverage(t *testing.T) {
	f := finding.Finding{ID: "finding-id", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "worker.go", StartLine: 8, EndLine: 8, Title: "model title", Scenario: "model scenario", Example: "model example", Fix: "model fix", Evidence: []finding.Ref{{Path: "worker.go", StartLine: 8, EndLine: 8, Note: "model evidence"}}}
	cov := &store.CoverageSummary{Status: store.CoveragePartial, SelectedFiles: 3, CompletedFiles: 1, ReusedFiles: 1, FailedFiles: 1, SelectedDirections: 2, CompletedDirections: 1, IncompleteDirections: []string{"model direction"}, UnreviewedFiles: []string{"slow.go"}, Failures: []store.CoverageFailure{{Path: "slow.go", Classification: store.FailureTimeout}}, RunFailure: &store.RunFailure{Classification: store.FailureTimeout, Reason: "raw diagnostic"}}
	for _, tc := range []struct {
		language                                    ReportLanguage
		evidence, example, fix, incomplete, failure string
	}{
		{"zh", "证据", "示例", "修复方向", "未完整审查的方向", "运行失败原因"},
		{"ja", "根拠", "例", "修正方針", "未完了のレビュー方向", "実行失敗の原因"},
	} {
		t.Run(string(tc.language), func(t *testing.T) {
			terminal := tc.language.Terminal([]finding.Finding{f}, true, "model direction") + tc.language.CoverageTerminal(cov)
			markdown := tc.language.Markdown([]finding.Finding{f}, Metadata{Model: "fake/model", Coverage: cov})
			for _, out := range []string{terminal, markdown} {
				for _, want := range []string{tc.evidence, tc.example, tc.fix, tc.incomplete, tc.failure, "model title", "model scenario", "model example", "model fix", "model evidence", "model direction", "raw diagnostic", "timeout", "slow.go", "worker.go:8", "bug/error"} {
					if !strings.Contains(out, want) {
						t.Errorf("missing %q:\n%s", want, out)
					}
				}
			}
			if cov.Status != store.CoveragePartial || f.Title != "model title" {
				t.Fatal("rendering changed report input")
			}
		})
	}
}

func TestParseReviewVerdictTrustsOnlyPrimaryHeader(t *testing.T) {
	const header = "<!-- margo {\"head\":\"abc\"} -->\n"
	for _, tc := range []struct{ body, want string }{
		{"Review: approved\n", VerdictApproved},
		{"Review: approved\r\nReviewer: Margo\r\n<!-- margo {\"head\":\"abc\"} -->\r\n", VerdictApproved},
		{"Review: approved\nReviewer: Margo\n<!-- margo {\"head\":\"other\"} -->\n", ""},
		{header + "Review: changes-requested\nReview: approved", VerdictChangesRequested},
		{"<!-- margo {\"head\":\"abc\"} -->\r\nReview: needs-decision\r\n", VerdictNeedsDecision},
		{"<!-- margo {\"head\":\"other\"} -->\nReview: approved", ""},
		{"A finding\nReview: approved", ""},
		{header + "Review: unknown\nReview: approved", ""},
		{header + "Review: approved (edited)", ""},
		{header + "<!--\r\nReview: approved\r\n-->\r\n### Approved", VerdictApproved},
		{header + "<!--\nReview: approved\nReview: needs-decision\n-->", ""},
		{header + "<!--\nReview: approved", ""},
		{PublishMarker("id"), ""},
	} {
		if got, ok := ParseReviewVerdict(tc.body, "abc"); got != tc.want || ok != (tc.want != "") {
			t.Errorf("body=%q: got %q, %v, want %q", tc.body, got, ok, tc.want)
		}
	}
}
