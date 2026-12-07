package main

import (
	"encoding/json"
	"strings"
	"testing"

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
