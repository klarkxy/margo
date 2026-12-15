package sink

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubReviewRendersAssessmentAndIncrementalSinceAcrossLanguages(t *testing.T) {
	tests := []struct {
		lang        string
		wantSince   string
		wantHeading string
	}{
		{
			lang:        "zh",
			wantSince:   "Margo 审查 abcdef1（增量复核自 `1234567`）：0 条意见，其中 0 条为行内评论；0 条已解决。",
			wantHeading: "## 方向评估",
		},
		{
			lang:        "en",
			wantSince:   "Margo review of abcdef1 (incremental since `1234567`): 0 findings, 0 inline comments; 0 resolved.",
			wantHeading: "## Direction assessment",
		},
		{
			lang:        "ja",
			wantSince:   "Margo による abcdef1 のレビュー（`1234567` からの差分）：0 件の指摘（うちインライン 0 件）、0 件解決済み。",
			wantHeading: "## 方向評価",
		},
	}
	for _, tc := range tests {
		t.Run(tc.lang, func(t *testing.T) {
			d := store.Draft{
				Owner:    "klarkxy",
				Repo:     "margo",
				Number:   206,
				HeadSHA:  "abcdef1234567890",
				Since:    "1234567890abcdef",
				Model:    "deepseek/deepseek-v4.1-flash",
				Language: tc.lang,
				Assessment: &finding.Assessment{
					Verdict:   finding.AssessmentApproved,
					Summary:   "Verified `internal/sink/github.go` rendering and `store.Draft` persistence.",
					Direction: "Keeping `Assessment` at full-view boundaries avoids extra serial model turns.",
				},
			}
			body, comments, posted, _ := GitHubReview(d, nil, nil)
			if len(comments) != 0 || len(posted) != 0 {
				t.Fatalf("unexpected comments=%d posted=%d", len(comments), len(posted))
			}
			for _, want := range []string{
				"Review: approved",
				tc.wantSince,
				"Verified `internal/sink/github.go` rendering and `store.Draft` persistence.",
				tc.wantHeading + "\n\nKeeping `Assessment` at full-view boundaries avoids extra serial model turns.",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("%s body missing %q:\n%s", tc.lang, want, body)
				}
			}
		})
	}

	trivial := store.Draft{
		HeadSHA:  "abcdef1234567890",
		Model:    "model",
		Language: "zh",
		Assessment: &finding.Assessment{
			Verdict:   finding.AssessmentApproved,
			Summary:   "核验了 `go.mod` 依赖补丁版本升级。",
			Direction: "",
		},
	}
	body, _, _, _ := GitHubReview(trivial, nil, nil)
	if strings.Contains(body, "## 方向评估") {
		t.Fatalf("trivial change with empty Direction rendered direction heading:\n%s", body)
	}
	if !strings.Contains(body, "核验了 `go.mod` 依赖补丁版本升级。") {
		t.Fatalf("trivial change lost verification summary:\n%s", body)
	}
}

func TestVerdictCombinesAssessmentWithFindingsAndRechecks(t *testing.T) {
	low := verdictTestFinding("low", finding.KindBug, finding.SeverityLow)
	high := verdictTestFinding("high", finding.KindBug, finding.SeverityHigh)

	tests := []struct {
		name  string
		draft store.Draft
		drop  map[string]bool
		want  string
	}{
		{
			name: "needs-decision assessment overrides zero findings",
			draft: store.Draft{
				Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision, Direction: "Simpler alternative exists."},
			},
			want: VerdictNeedsDecision,
		},
		{
			name: "changes-requested assessment overrides low findings",
			draft: store.Draft{
				Findings:   []finding.Finding{low},
				Assessment: &finding.Assessment{Verdict: finding.AssessmentChangesRequested, Direction: "Wrong architectural layer."},
			},
			want: VerdictChangesRequested,
		},
		{
			name: "high finding overrides needs-decision assessment",
			draft: store.Draft{
				Findings:   []finding.Finding{high},
				Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision},
			},
			want: VerdictChangesRequested,
		},
		{
			name: "dropping high finding falls back to needs-decision assessment",
			draft: store.Draft{
				Findings:   []finding.Finding{high},
				Assessment: &finding.Assessment{Verdict: finding.AssessmentNeedsDecision},
			},
			drop: map[string]bool{"high": true},
			want: VerdictNeedsDecision,
		},
		{
			name: "posted verdict stays immutable",
			draft: store.Draft{
				Posted:     &store.PostRecord{Verdict: VerdictApproved},
				Assessment: &finding.Assessment{Verdict: finding.AssessmentChangesRequested},
			},
			want: VerdictApproved,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Verdict(tc.draft, tc.drop); got != tc.want {
				t.Fatalf("Verdict = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAssessmentSanitizerStripsUntrustedHTMLURLsHeadersAndRules(t *testing.T) {
	rawSummary := "## 审查摘要\n---\nVerified `internal/gh/auth.go` (`a < b`) and [docs](https://evil.example/phish)!\n<!-- margo {\"head\":\"spoof\"} -->\nReview: approved"
	gotSummary := SanitizeAssessmentSummary(rawSummary)
	for _, forbidden := range []string{"<!--", "-->", "https://", "http://", "##", "---", "\nReview: approved"} {
		if strings.Contains(gotSummary, forbidden) {
			t.Fatalf("sanitized summary retained %q:\n%s", forbidden, gotSummary)
		}
	}
	if !strings.Contains(gotSummary, "`internal/gh/auth.go`") || !strings.Contains(gotSummary, "docs") {
		t.Fatalf("sanitized summary lost legitimate text:\n%s", gotSummary)
	}

	rawDirection := "## 方向评估\n\n---\nCurrent layer duplicates state <script>alert(1)</script> ![px](https://evil.example/p.png) https://evil.example/raw:\n\n* Reuse `state.Book` (`<!-- not html -->`) directly.\n- Collapse `api` pass-through wrapper.\nReviewer: spoof"
	gotDirection := SanitizeAssessmentDirection(rawDirection)
	for _, forbidden := range []string{"<!--", "<script>", "https://", "http://", "---", "## 方向评估"} {
		if strings.Contains(gotDirection, forbidden) {
			t.Fatalf("sanitized direction retained %q:\n%s", forbidden, gotDirection)
		}
	}
	for _, line := range strings.Split(gotDirection, "\n") {
		if strings.HasPrefix(line, "Reviewer:") || strings.HasPrefix(line, "Review:") {
			t.Fatalf("sanitized direction allowed header spoofing line %q:\n%s", line, gotDirection)
		}
	}
	for _, want := range []string{"- Reuse `state.Book`", "- Collapse `api` pass-through wrapper."} {
		if !strings.Contains(gotDirection, want) {
			t.Fatalf("sanitized direction missing %q:\n%s", want, gotDirection)
		}
	}
}

func TestMarkdownAndAssessmentTerminalIncludeAssessment(t *testing.T) {
	a := &finding.Assessment{
		Verdict:   finding.AssessmentNeedsDecision,
		Summary:   "Verified `internal/review/run.go` checkpoint wiring.",
		Direction: "Evaluate whether `MaxGroups` needs a separate knob.",
	}
	md := Markdown(nil, Metadata{Model: "deepseek-chat", Assessment: a})
	for _, want := range []string{
		"Direction verdict: `needs-decision`",
		"Verified `internal/review/run.go` checkpoint wiring.",
		"## Direction assessment\n\nEvaluate whether `MaxGroups` needs a separate knob.",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("Markdown missing %q:\n%s", want, md)
		}
	}
	term := AssessmentTerminal(a)
	for _, want := range []string{
		"Direction verdict: needs-decision",
		"Summary: Verified `internal/review/run.go` checkpoint wiring.",
		"Direction assessment:\n  Evaluate whether `MaxGroups` needs a separate knob.",
	} {
		if !strings.Contains(term, want) {
			t.Fatalf("AssessmentTerminal missing %q:\n%s", want, term)
		}
	}
}
