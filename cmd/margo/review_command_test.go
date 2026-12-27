package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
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

func TestResolveReviewFSBackend(t *testing.T) {
	tests := []struct {
		name          string
		flagBackend   string
		configBackend string
		base          string
		head          string
		want          string
	}{
		{name: "worktree default local", want: "local"},
		{name: "worktree vs base default local", base: "main", want: "local"},
		{name: "committed range defaults to git-tree", base: "main", head: "HEAD", want: "git-tree"},
		{name: "committed range respects flag local", flagBackend: "local", base: "main", head: "HEAD", want: "local"},
		{name: "committed range respects config local", configBackend: "local", base: "main", head: "HEAD", want: "local"},
		{name: "committed range respects config layerfs", configBackend: "layerfs", base: "main", head: "HEAD", want: "layerfs"},
		{name: "flag overrides config in range", flagBackend: "layerfs", configBackend: "local", base: "main", head: "HEAD", want: "layerfs"},
		{name: "worktree respects flag layerfs", flagBackend: "layerfs", want: "layerfs"},
		{name: "worktree respects config git-tree", configBackend: "git-tree", want: "git-tree"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveReviewFSBackend(tc.flagBackend, tc.configBackend, tc.base, tc.head); got != tc.want {
				t.Fatalf("resolveReviewFSBackend(%q, %q, %q, %q) = %q, want %q", tc.flagBackend, tc.configBackend, tc.base, tc.head, got, tc.want)
			}
		})
	}
}

func setupReviewCommandStubs(t *testing.T, cfgFSBackend string) *source.Options {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	// Repository identity is resolved before the source stub. Keep these
	// tests independent of the host checkout and its remotes.
	t.Chdir(initRepoWithRemote(t, ""))
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "fake", BaseURL: "https://example.invalid/v1", APIKeyEnv: "MARGO_TEST_KEY"}}
	cfg.Model = "fake/model"
	cfg.FS.Backend = cfgFSBackend
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var gotOpts source.Options
	oldPrepare := prepareLocalSource
	oldExec := executeLocalReview
	t.Cleanup(func() {
		prepareLocalSource = oldPrepare
		executeLocalReview = oldExec
	})
	prepareLocalSource = func(_ context.Context, opts source.Options) (*source.ReviewInput, func(), error) {
		gotOpts = opts
		mode := source.ModeWorktree
		if opts.Head != "" {
			mode = source.ModeRange
		}
		return &source.ReviewInput{Mode: mode, Base: opts.Base, Head: opts.Head}, func() {}, nil
	}
	executeLocalReview = func(_ context.Context, _ store.Config, _ runner.ReviewOptions, _ *source.ReviewInput) (review.Result, error) {
		return review.Result{Model: "fake/model"}, nil
	}
	return &gotOpts
}

func TestRunReviewDefaultsFSBackendByMode(t *testing.T) {
	tests := []struct {
		name         string
		cfgFSBackend string
		args         []string
		wantBackend  string
	}{
		{name: "committed range defaults git-tree", args: []string{"--base", "main", "--head", "HEAD", "--json"}, wantBackend: "git-tree"},
		{name: "committed range flag local", args: []string{"--base", "main", "--head", "HEAD", "--fs", "local", "--json"}, wantBackend: "local"},
		{name: "committed range config local", cfgFSBackend: "local", args: []string{"--base", "main", "--head", "HEAD", "--json"}, wantBackend: "local"},
		{name: "worktree with base defaults local", args: []string{"--base", "main", "--json"}, wantBackend: "local"},
		{name: "worktree defaults local", args: []string{"--json"}, wantBackend: "local"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOpts := setupReviewCommandStubs(t, tc.cfgFSBackend)
			var code int
			stdout, stderr := captureOutput(t, func() {
				code = runReview(tc.args)
			})
			if code != 0 {
				t.Fatalf("runReview(%v) exit=%d, stderr=%q, stdout=%q", tc.args, code, stderr, stdout)
			}
			if gotOpts.FSBackend != tc.wantBackend {
				t.Fatalf("runReview(%v) FSBackend = %q, want %q", tc.args, gotOpts.FSBackend, tc.wantBackend)
			}
		})
	}
}

func TestFinishLocalReviewPartialFindingsOnError(t *testing.T) {
	sampleFinding := finding.Finding{
		Kind:      finding.KindBug,
		Severity:  finding.SeverityError,
		Path:      "pkg/foo.go",
		StartLine: 10,
		EndLine:   12,
		Title:     "Nil dereference on empty response",
		Scenario:  "Calling handler with empty body panics.",
	}
	baseResult := review.Result{
		Model:                "fake/model",
		Findings:             []finding.Finding{sampleFinding},
		IncompleteDirections: []string{"concurrency"},
		Warnings:             []string{"ignored invalid .margo/checklists.json from base revision"},
		LogDir:               "partial-logs",
	}

	t.Run("json renders partial findings and warning with error exit", func(t *testing.T) {
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = finishLocalReview(baseResult, fmt.Errorf("review timed out: %w", context.DeadlineExceeded), "fake/model", false, true, false, false, "en")
		})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if !strings.Contains(stderr, "review timed out") || !strings.Contains(stderr, "log artifacts: partial-logs") {
			t.Fatalf("stderr = %q, want error and log artifacts", stderr)
		}
		var payload struct {
			Findings []finding.Finding `json:"findings"`
			Metadata sink.Metadata     `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("invalid JSON stdout (%v):\n%s", err, stdout)
		}
		if len(payload.Findings) != 1 || payload.Findings[0].Title != sampleFinding.Title {
			t.Fatalf("findings = %+v, want 1 partial finding", payload.Findings)
		}
		if len(payload.Metadata.IncompleteDirections) != 1 || payload.Metadata.IncompleteDirections[0] != "concurrency" {
			t.Fatalf("incomplete_directions = %v, want [concurrency]", payload.Metadata.IncompleteDirections)
		}
		if len(payload.Metadata.Warnings) != 2 || !strings.Contains(payload.Metadata.Warnings[1], "Partial review results:") {
			t.Fatalf("warnings = %v, want checklist warning + appended partial error warning", payload.Metadata.Warnings)
		}
	})

	t.Run("markdown renders partial findings on cancel with exit 3", func(t *testing.T) {
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = finishLocalReview(baseResult, fmt.Errorf("review canceled: %w", context.Canceled), "fake/model", false, false, true, false, "en")
		})
		if code != 3 {
			t.Fatalf("exit = %d, want 3", code)
		}
		if !strings.Contains(stderr, "review canceled") {
			t.Fatalf("stderr = %q, want cancel error", stderr)
		}
		for _, want := range []string{"# Margo review", sampleFinding.Title, "concurrency", "Partial review results:"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("markdown stdout missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("terminal renders partial findings and does not duplicate existing partial warning", func(t *testing.T) {
		res := baseResult
		res.Warnings = []string{"Partial findings preserved after timeout (1 incomplete direction)."}
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = finishLocalReview(res, context.DeadlineExceeded, "fake/model", false, false, false, false, "en")
		})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if !strings.Contains(stderr, "deadline exceeded") {
			t.Fatalf("stderr = %q, want deadline error", stderr)
		}
		if !strings.Contains(stdout, sampleFinding.Title) || !strings.Contains(stdout, "concurrency") {
			t.Fatalf("terminal stdout missing partial finding or incomplete direction:\n%s", stdout)
		}
		if strings.Contains(stdout, "Partial review results:") {
			t.Fatalf("unexpected duplicate partial warning in stdout:\n%s", stdout)
		}
	})

	t.Run("unrelated truncation warning still appends partial error warning", func(t *testing.T) {
		res := baseResult
		res.Warnings = []string{"reviewer-d1 stopped at context window limit before completing; review coverage may be incomplete."}
		var code int
		stdout, _ := captureOutput(t, func() {
			code = finishLocalReview(res, errors.New("provider stream stalled"), "fake/model", false, true, false, false, "en")
		})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		var payload struct {
			Metadata sink.Metadata `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("invalid JSON stdout (%v):\n%s", err, stdout)
		}
		if len(payload.Metadata.Warnings) != 2 || !strings.Contains(payload.Metadata.Warnings[1], "Partial review results: provider stream stalled") {
			t.Fatalf("warnings = %v, want truncation warning + appended partial error warning", payload.Metadata.Warnings)
		}
	})

	t.Run("verbose terminal and json avoid duplicate log artifacts line", func(t *testing.T) {
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = finishLocalReview(baseResult, context.DeadlineExceeded, "fake/model", false, false, false, true, "en")
		})
		if code != 1 {
			t.Fatalf("verbose terminal exit = %d, want 1", code)
		}
		if got := strings.Count(stdout, "log artifacts: partial-logs"); got != 1 {
			t.Fatalf("verbose terminal stdout log artifacts count = %d, want 1:\n%s", got, stdout)
		}
		if got := strings.Count(stderr, "log artifacts: partial-logs"); got != 0 {
			t.Fatalf("verbose terminal stderr duplicated log artifacts (%d):\n%s", got, stderr)
		}

		stdout, stderr = captureOutput(t, func() {
			code = finishLocalReview(baseResult, context.DeadlineExceeded, "fake/model", false, true, false, true, "en")
		})
		if code != 1 {
			t.Fatalf("verbose json exit = %d, want 1", code)
		}
		if !json.Valid([]byte(stdout)) {
			t.Fatalf("verbose json stdout invalid:\n%s", stdout)
		}
		if got := strings.Count(stderr, "log artifacts: partial-logs"); got != 1 {
			t.Fatalf("verbose json stderr log artifacts count = %d, want 1:\n%s", got, stderr)
		}
	})

	t.Run("discussion incomplete warning still appends partial error warning", func(t *testing.T) {
		res := baseResult
		res.Warnings = []string{"Some requirement discussions could not be read; acceptance criteria may be incomplete."}
		var code int
		stdout, _ := captureOutput(t, func() {
			code = finishLocalReview(res, errors.New("provider stream stalled"), "fake/model", false, true, false, false, "en")
		})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if !strings.Contains(stdout, "Partial review results: provider stream stalled") {
			t.Fatalf("expected appended partial warning alongside discussion warning:\n%s", stdout)
		}
	})

	t.Run("zero findings on error keeps stdout empty", func(t *testing.T) {
		res := review.Result{Model: "fake/model", LogDir: "empty-logs"}
		var code int
		stdout, stderr := captureOutput(t, func() {
			code = finishLocalReview(res, context.DeadlineExceeded, "fake/model", false, true, false, false, "en")
		})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if stdout != "" {
			t.Fatalf("expected empty stdout when no partial findings exist, got %q", stdout)
		}
		if !strings.Contains(stderr, "deadline exceeded") || !strings.Contains(stderr, "log artifacts: empty-logs") {
			t.Fatalf("stderr = %q, want error and log artifacts", stderr)
		}
	})
}

func TestRunReviewEmitsPartialJSONOnError(t *testing.T) {
	setupReviewCommandStubs(t, "")
	executeLocalReview = func(_ context.Context, _ store.Config, _ runner.ReviewOptions, _ *source.ReviewInput) (review.Result, error) {
		return review.Result{
			Model:      "fake/model",
			Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Planner summary."},
			Coverage:   &store.CoverageSummary{Status: store.CoveragePartial, SelectedDirections: 2, CompletedDirections: 1, FailedDirections: 1},
			Findings: []finding.Finding{{
				Kind:      finding.KindBug,
				Severity:  finding.SeverityWarning,
				Path:      "a.go",
				StartLine: 3,
				EndLine:   3,
				Title:     "Unchecked error return",
				Scenario:  "Write error is silently discarded.",
			}},
			IncompleteDirections: []string{"security"},
			LogDir:               "run-logs",
		}, fmt.Errorf("active review timed out: %w", context.DeadlineExceeded)
	}
	var code int
	stdout, stderr := captureOutput(t, func() {
		code = runReview([]string{"--base", "main", "--head", "HEAD", "--json"})
	})
	if code != 1 {
		t.Fatalf("exit = %d, want 1, stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "active review timed out") {
		t.Fatalf("stderr = %q, want timeout error", stderr)
	}
	var payload struct {
		Findings []finding.Finding `json:"findings"`
		Metadata sink.Metadata     `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("invalid JSON stdout (%v):\n%s", err, stdout)
	}
	if len(payload.Findings) != 1 || payload.Findings[0].Title != "Unchecked error return" {
		t.Fatalf("unexpected findings: %+v", payload.Findings)
	}
	if payload.Metadata.Assessment == nil || payload.Metadata.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("unexpected partial assessment: %+v", payload.Metadata.Assessment)
	}
	if len(payload.Metadata.IncompleteDirections) != 1 || payload.Metadata.IncompleteDirections[0] != "security" {
		t.Fatalf("unexpected incomplete directions: %v", payload.Metadata.IncompleteDirections)
	}
	if len(payload.Metadata.Warnings) == 0 || !strings.Contains(payload.Metadata.Warnings[0], "Partial review results:") {
		t.Fatalf("unexpected warnings: %v", payload.Metadata.Warnings)
	}
}

func TestLocalReviewAssessmentReflectsCoverage(t *testing.T) {
	for _, status := range []store.CoverageStatus{store.CoverageFailed, store.CoveragePartial} {
		t.Run(string(status), func(t *testing.T) {
			res := review.Result{
				Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Summary.", Direction: "Design."},
				Coverage:   &store.CoverageSummary{Status: status, SelectedFiles: 59, FailedFiles: 59, SelectedDirections: 4, FailedDirections: 4},
				Findings:   []finding.Finding{},
			}
			if status == store.CoveragePartial {
				res.Coverage.CompletedDirections, res.Coverage.FailedDirections = 1, 3
			}
			for _, format := range []string{"json", "md", "terminal"} {
				var code int
				out, stderr := captureOutput(t, func() {
					code = finishLocalReview(res, nil, "fake", false, format == "json", format == "md", false, "en")
				})
				if code != 0 || strings.Contains(out, "approved") || !strings.Contains(out, "needs-decision") {
					t.Errorf("%s: exit=%d stdout=%s stderr=%s", format, code, out, stderr)
				}
				if format == "json" {
					var got struct {
						Findings []finding.Finding
						Metadata sink.Metadata
					}
					if err := json.Unmarshal([]byte(out), &got); err != nil || got.Findings == nil || got.Metadata.Assessment == nil ||
						got.Metadata.Assessment.Summary != "Summary." || got.Metadata.Assessment.Direction != "Design." ||
						got.Metadata.Coverage == nil || got.Metadata.Coverage.Status != status {
						t.Errorf("JSON contract: %s, err=%v", out, err)
					}
				}
			}
			if res.Assessment.Verdict != finding.AssessmentApproved {
				t.Fatal("mutated the caller's assessment")
			}
		})
	}
}
