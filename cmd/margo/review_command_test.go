package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

func TestVerboseReviewPreservesJSON(t *testing.T) {
	var code int
	out := captureStdout(t, func() {
		code = printLocalReview(review.Result{LogDir: "test-logs"}, sink.Metadata{LogDir: "test-logs"}, true, false, true, "")
	})
	if code != 0 || !json.Valid([]byte(out)) || !strings.Contains(out, "test-logs") {
		t.Fatalf("exit = %d, stdout = %q", code, out)
	}
}

func TestReviewProgress(t *testing.T) {
	var out strings.Builder
	reviewProgress(&out, true)("prepare")
	if out.Len() != 0 {
		t.Fatalf("structured review wrote progress: %q", out.String())
	}
	reviewProgress(&out, false)("directions 1/3")
	prefix, stage, ok := strings.Cut(out.String(), "]: ")
	timestamp, okPrefix := strings.CutPrefix(prefix, "Review progress [")
	if !ok || !okPrefix || stage != "directions 1/3\n" {
		t.Fatalf("unexpected progress line: %q", out.String())
	}
	if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
		t.Fatalf("invalid progress timestamp: %v", err)
	}
}

func TestPrintReviewSummary(t *testing.T) {
	result := review.Result{
		Usage:    llm.Usage{UncachedInput: 10, CacheRead: 20, CacheWrite: 10, Output: 6, Reasoning: 4},
		LogDir:   "review-logs",
		Duration: time.Second,
	}
	const usage = "usage: total=46 tokens (uncached_input=10 cache_read=20 cache_write=10 output=6 reasoning=4)"
	var out strings.Builder
	printReviewSummary(&out, result, false, "")
	if got, want := out.String(), usage+"\n"; got != want {
		t.Errorf("default summary = %q, want %q", got, want)
	}
	out.Reset()
	printReviewSummary(&out, result, true, "")
	if got, want := out.String(), "log artifacts: review-logs\n"+usage+" cache_hit_rate=50.0% duration=1s\n"; got != want {
		t.Errorf("verbose summary = %q, want %q", got, want)
	}
}

func TestResolvePlan(t *testing.T) {
	tests := []struct {
		name       string
		configPlan string
		flagPlan   string
		want       string
	}{
		{name: "flag overrides config", configPlan: "groups", flagPlan: "survey", want: "survey"},
		{name: "config plan", configPlan: "groups", want: "groups"},
		{name: "default survey", want: "survey"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := runner.ResolvePlan(tc.configPlan, tc.flagPlan); got != tc.want {
				t.Fatalf("runner.ResolvePlan(%q, %q) = %q, want %q", tc.configPlan, tc.flagPlan, got, tc.want)
			}
		})
	}
}

func TestLocalReviewOutputsCoverageSummary(t *testing.T) {
	cov := &store.CoverageSummary{
		Status:          store.CoveragePartial,
		Mode:            "groups",
		SelectedFiles:   2,
		CompletedFiles:  1,
		FailedFiles:     1,
		UnreviewedFiles: []string{"z.go", ".env"},
		Failures: []store.CoverageFailure{
			{Path: "z.go", Classification: store.FailureTimeout, Reason: "timed out"},
			{Path: ".env", Classification: store.FailureTimeout, Reason: "secret"},
		},
	}
	res := review.Result{LogDir: "test-logs", Coverage: cov}
	jsonOut := captureStdout(t, func() {
		if code := printLocalResult(res, "fake", false, true, false, false, ""); code != 0 {
			t.Fatalf("json exit = %d", code)
		}
	})
	if !json.Valid([]byte(jsonOut)) || !strings.Contains(jsonOut, `"status": "partial"`) || !strings.Contains(jsonOut, `"z.go"`) {
		t.Fatalf("unexpected json output:\n%s", jsonOut)
	}
	if strings.Contains(jsonOut, ".env") {
		t.Fatalf("sensitive path leaked in json output:\n%s", jsonOut)
	}
	mdOut := captureStdout(t, func() {
		if code := printLocalResult(res, "fake", false, false, true, false, ""); code != 0 {
			t.Fatalf("md exit = %d", code)
		}
	})
	if !strings.Contains(mdOut, "Coverage: `partial` (1/2 files)") || !strings.Contains(mdOut, "`z.go` (`timeout`)") || strings.Contains(mdOut, ".env") {
		t.Fatalf("unexpected md output:\n%s", mdOut)
	}
	termOut := captureStdout(t, func() {
		if code := printLocalResult(res, "fake", false, false, false, false, ""); code != 0 {
			t.Fatalf("term exit = %d", code)
		}
	})
	if !strings.Contains(termOut, "Coverage: partial (1/2 files)") || !strings.Contains(termOut, "- z.go (timeout)") || strings.Contains(termOut, ".env") {
		t.Fatalf("unexpected terminal output:\n%s", termOut)
	}
}

func TestLocalReviewReportUsesEffectiveLanguage(t *testing.T) {
	result := review.Result{
		Assessment: &finding.Assessment{Verdict: sink.VerdictNeedsDecision, Summary: "model summary", Direction: "model direction"},
		Coverage: &store.CoverageSummary{
			Status: store.CoveragePartial, SelectedFiles: 2, CompletedFiles: 1, FailedFiles: 1,
			UnreviewedFiles: []string{"slow.go"},
			Failures:        []store.CoverageFailure{{Path: "slow.go", Classification: store.FailureTimeout}},
		},
		Warnings: []string{"raw diagnostic"},
	}
	output := func(l sink.ReportLanguage, asJSON, asMarkdown bool) string {
		return captureStdout(t, func() {
			if code := printLocalResult(result, "fake/model", true, asJSON, asMarkdown, false, l); code != 0 {
				t.Fatalf("printLocalResult exit = %d", code)
			}
		})
	}
	englishJSON := output("en", true, false)
	if !json.Valid([]byte(englishJSON)) || !strings.Contains(englishJSON, `"verdict": "needs-decision"`) || !strings.Contains(englishJSON, `"status": "partial"`) {
		t.Fatalf("unexpected English JSON:\n%s", englishJSON)
	}
	for _, tc := range []struct {
		lang                                      sink.ReportLanguage
		terminal, markdown, noFindings, liveInput string
	}{
		{"zh", "审查覆盖率: 部分完成 (1/2 个文件)", "# Margo 审查报告", "未发现问题。", "正在审查实时工作区"},
		{"ja", "レビューカバレッジ: 一部完了 (1/2 ファイル)", "# Margo レビュー", "指摘事項はありません。", "作業ツリーを直接レビューしています"},
	} {
		t.Run(string(tc.lang), func(t *testing.T) {
			for _, mode := range []bool{false, true} {
				out := output(tc.lang, false, mode)
				framing := tc.terminal
				if mode {
					framing = tc.markdown
				}
				for _, want := range []string{framing, tc.noFindings, tc.liveInput, "model summary", "model direction", "raw diagnostic", "slow.go", "timeout"} {
					if !strings.Contains(out, want) {
						t.Errorf("missing %q (Markdown=%t):\n%s", want, mode, out)
					}
				}
			}
			if got := output(tc.lang, true, false); got != englishJSON {
				t.Errorf("locale changed JSON:\n%s\nwant:\n%s", got, englishJSON)
			}
		})
	}
}
