package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
)

func TestVerboseReviewPreservesJSON(t *testing.T) {
	var code int
	out := captureStdout(t, func() {
		code = printLocalReview(review.Result{LogDir: "test-logs"}, sink.Metadata{LogDir: "test-logs"}, true, false, true)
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
	printReviewSummary(&out, result, false)
	if got, want := out.String(), usage+"\n"; got != want {
		t.Errorf("default summary = %q, want %q", got, want)
	}
	out.Reset()
	printReviewSummary(&out, result, true)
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
