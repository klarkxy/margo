package main

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"iter"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestLoadAACRSamplesJSONAndJSONL(t *testing.T) {
	dir := t.TempDir()

	jsonlPath := filepath.Join(dir, "aacr.jsonl")
	jsonlData := strings.Join([]string{
		`{"instance_id":"org/repo#101","repo":"org/repo","base_sha":"aaa","head_sha":"bbb","pr_title":"Fix cache","patch":"diff --git a/cache.go b/cache.go\n--- a/cache.go\n+++ b/cache.go\n@@ -1,1 +1,2 @@\n package c\n+var x = 1\n","ground_truth":[{"comment_id":"gt1","file_path":"b/cache.go","line_number":2,"comment":"Race on x","category":"bug"},{"file_path":"cache.go","line":1,"body":"Noise","label":"false_positive"}]}`,
		`{"id":"sample-2","repository":"org/other","base_commit":"ccc","head_commit":"ddd","comments":[{"path":"a/b/file.go","start_line":10,"end_line":12,"summary":"Nil deref"}]}`,
	}, "\n")
	if err := os.WriteFile(jsonlPath, []byte(jsonlData), 0o600); err != nil {
		t.Fatal(err)
	}

	samples, err := LoadAACRSamples(jsonlPath)
	if err != nil {
		t.Fatalf("LoadAACRSamples JSONL failed: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("expected 2 samples, got %d", len(samples))
	}
	c0, err := samples[0].ToCase("")
	if err != nil {
		t.Fatalf("ToCase[0] failed: %v", err)
	}
	if c0.Name != "org-repo-101" || c0.Base != "aaa" || c0.Head != "bbb" || c0.PR == nil || c0.PR.Title != "Fix cache" {
		t.Fatalf("unexpected case 0: %+v", c0)
	}
	if len(c0.Expected) != 1 || c0.Expected[0].Path != "cache.go" || c0.Expected[0].StartLine != 2 || c0.Expected[0].ID != "gt1" {
		t.Fatalf("unexpected expected[0]: %+v", c0.Expected)
	}
	if len(c0.KnownFalse) != 1 || c0.KnownFalse[0].Path != "cache.go" || c0.KnownFalse[0].ID != "FP1" {
		t.Fatalf("unexpected known_false[0]: %+v", c0.KnownFalse)
	}
	c1, err := samples[1].ToCase("")
	if err != nil {
		t.Fatalf("ToCase[1] failed: %v", err)
	}
	if len(c1.Expected) != 1 || c1.Expected[0].Path != "a/b/file.go" {
		t.Fatalf("real a/b/ path must not be stripped: %+v", c1.Expected)
	}

	wrappedPath := filepath.Join(dir, "aacr-wrapped.json")
	wrappedData := `{"samples":[{"id":"s1","repo":"org/r","base":"111","head":"222","defects":[{"file":"main.go","new_line":5,"defect_description":"Leaked fd"}]}]}`
	if err := os.WriteFile(wrappedPath, []byte(wrappedData), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapped, err := LoadAACRSamples(wrappedPath)
	if err != nil {
		t.Fatalf("LoadAACRSamples wrapped failed: %v", err)
	}
	if len(wrapped) != 1 || len(wrapped[0].Comments) != 1 || wrapped[0].Comments[0].Path != "main.go" || wrapped[0].Comments[0].StartLine != 5 {
		t.Fatalf("unexpected wrapped sample: %+v", wrapped)
	}
}

func TestAACRSampleOfflineRunAndUnifiedMetrics(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	sample := AACRSample{
		ID:      "aacr-offline-1",
		Repo:    "example/offline-repo",
		Base:    "base123",
		Head:    "head456",
		PRTitle: "Add handler",
		Patch: strings.Join([]string{
			"diff --git a/handler.go b/handler.go",
			"--- a/handler.go",
			"+++ b/handler.go",
			"@@ -1,1 +1,4 @@",
			" package app",
			"+func Handle() {",
			"+    panic(\"boom\")",
			"+}",
		}, "\n") + "\n",
		Comments: []AACRComment{
			{ID: "G1", Path: "handler.go", StartLine: 3, EndLine: 3, Summary: "Unrecovered panic", Kind: "bug"},
			{ID: "G2", Path: "handler.go", StartLine: 40, EndLine: 40, Summary: "Missed bug", Kind: "bug"},
		},
	}

	outDir := filepath.Join(t.TempDir(), "sample-out")
	rep, err := runAACRSample(t.Context(), sample, "", "fake-offline", outDir, review.Options{
		Client: fixtureModel{text: `{"assessment":{"verdict":"changes-requested","summary":"panic","direction":""},"findings":[{"kind":"bug","severity":"error","path":"handler.go","start_line":3,"end_line":3,"title":"Panic in handler","scenario":"panics on call","evidence":[{"path":"handler.go","start_line":3,"end_line":3,"note":"panic call"}]}]}`},
		Model:  "fake-offline",
		Plan:   "groups",
		Experiments: review.Experiments{
			ReasoningFirst: true,
		},
	}, store.LogSettings{})
	if err != nil {
		t.Fatalf("runAACRSample offline failed: %v", err)
	}
	if rep.MatchedExpected != 1 || rep.TotalExpected != 2 || rep.TotalActual != 1 {
		t.Fatalf("unexpected totals: %+v", rep)
	}
	if math.Abs(rep.Precision-1.0) > 1e-9 || math.Abs(rep.Recall-0.5) > 1e-9 {
		t.Fatalf("unexpected P/R: P=%v R=%v", rep.Precision, rep.Recall)
	}
	wantF1 := 2.0 * 1.0 * 0.5 / 1.5
	if math.Abs(rep.F1-wantF1) > 1e-9 {
		t.Fatalf("unexpected F1: got %v want %v", rep.F1, wantF1)
	}
	if !rep.Experiments.ReasoningFirst {
		t.Fatalf("expected Experiments recorded in report: %+v", rep.Experiments)
	}
	if rep.EvidenceCheck == nil || rep.EvidenceCheck.VerifiedRefs != 1 || rep.EvidenceCheck.UnverifiedRefs != 0 {
		t.Fatalf("expected verified evidence check: %+v", rep.EvidenceCheck)
	}
	for _, name := range []string{"report.json", "report.md"} {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Fatalf("missing output %s: %v", name, err)
		}
	}
}

func TestCompareSuitesAndCLICompareOffline(t *testing.T) {
	baseCase := Case{
		Name: "case-1",
		Expected: []Expected{
			{ID: "E1", Path: "a.go", StartLine: 10, EndLine: 10},
			{ID: "E2", Path: "b.go", StartLine: 20, EndLine: 20},
		},
		KnownFalse: []Expected{
			{ID: "K1", Path: "c.go", StartLine: 30, EndLine: 30},
		},
	}

	baseReport := buildReport(baseCase, "m", "low", "survey", 2*time.Second, review.Result{
		Findings: []finding.Finding{
			{ID: "f1", Path: "a.go", StartLine: 10, EndLine: 10, Title: "hit"},
			{ID: "fp", Path: "c.go", StartLine: 30, EndLine: 30, Title: "false positive"},
		},
		Usage: llm.Usage{UncachedInput: 1000, CacheRead: 4000, Output: 500},
	})
	treatReport := buildReport(baseCase, "m", "low", "survey", 2500*time.Millisecond, review.Result{
		Findings: []finding.Finding{
			{ID: "f1", Path: "a.go", StartLine: 10, EndLine: 10, Title: "hit"},
		},
		Usage: llm.Usage{UncachedInput: 1200, CacheRead: 4200, Output: 600},
	})
	treatReport.Experiments = review.Experiments{ConservativeFilter: true}

	dirA := filepath.Join(t.TempDir(), "baseline")
	dirB := filepath.Join(t.TempDir(), "treatment")
	outCmp := filepath.Join(t.TempDir(), "cmp")
	if err := WriteSuiteReports(dirA, AggregateSuite("eval/cases", "", "m", "low", "survey", review.Experiments{}, []Report{baseReport})); err != nil {
		t.Fatal(err)
	}
	if err := WriteSuiteReports(dirB, AggregateSuite("eval/cases", "", "m", "low", "survey", review.Experiments{ConservativeFilter: true}, []Report{treatReport})); err != nil {
		t.Fatal(err)
	}

	code := run([]string{"compare", dirA, dirB, "--label-a", "base", "--label-b", "filter", "--out", outCmp})
	if code != 0 {
		t.Fatalf("margo-eval compare exited with %d", code)
	}

	rawJSON, err := os.ReadFile(filepath.Join(outCmp, "comparison.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cmp ComparisonReport
	if err := json.Unmarshal(rawJSON, &cmp); err != nil {
		t.Fatal(err)
	}
	if cmp.PairedCases != 1 {
		t.Fatalf("expected 1 paired case, got %d", cmp.PairedCases)
	}
	if math.Abs(cmp.Delta.Precision-0.5) > 1e-9 {
		t.Fatalf("expected delta precision +0.5, got %v", cmp.Delta.Precision)
	}
	if math.Abs(cmp.Delta.Recall-0.0) > 1e-9 {
		t.Fatalf("expected delta recall 0.0, got %v", cmp.Delta.Recall)
	}
	if cmp.Delta.KnownFalseHits != -1 {
		t.Fatalf("expected delta known FP hits -1, got %d", cmp.Delta.KnownFalseHits)
	}
	if cmp.Delta.DurationMs != 500 || cmp.Delta.TotalTokens != 500 {
		t.Fatalf("unexpected latency/token delta: %+v", cmp.Delta)
	}

	mdBytes, err := os.ReadFile(filepath.Join(outCmp, "comparison.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(mdBytes)
	for _, want := range []string{
		"# Paired A/B Eval Comparison: base vs filter",
		"| Precision | 50.0% | 100.0% | +50.0% |",
		"| Known FP hits | 1/1 | 0/1 | -1 |",
		"| case-1 |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("comparison.md missing %q:\n%s", want, md)
		}
	}
}

// TestMargoEvalHasNoGitHubWriteImports enforces the AGENTS.md offline safety red line:
// ordinary eval code in cmd/margo-eval must never import GitHub client or sink write packages.
func TestMargoEvalHasNoGitHubWriteImports(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		"github.com/klarkxy/margo/internal/gh",
		"github.com/klarkxy/margo/internal/sink",
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for _, bad := range forbidden {
				if path == bad || strings.HasPrefix(path, bad+"/") {
					t.Errorf("%s imports forbidden GitHub/sink package %q", entry.Name(), path)
				}
			}
		}
	}
}

func TestAACRUnmarshalPriorityAndSanitizeDeduplication(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "dup.jsonl")
	// Record 1 has BOTH ground_truth and review_comments: must pick ground_truth ONLY (not concatenate).
	// Record 2 and 3 have colliding sanitized IDs ("org/repo#1" vs "org-repo-1"): must deduplicate!
	lines := []string{
		`{"id":"org/repo#1","repo":"org/repo","base":"a","head":"b","ground_truth":[{"path":"x.go","line":1,"summary":"real defect"}],"review_comments":[{"path":"x.go","line":2,"summary":"nit chat"}]}`,
		`{"id":"org-repo-1","repo":"org/repo","base":"a","head":"b","comments":[{"path":"y.go","line":3,"summary":"second"}]}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := LoadAACRSamples(p)
	if err != nil {
		t.Fatalf("LoadAACRSamples failed: %v", err)
	}
	if len(samples[0].Comments) != 1 || samples[0].Comments[0].Summary != "real defect" {
		t.Fatalf("expected only highest-priority ground_truth list, got %+v", samples[0].Comments)
	}
	if sanitize(samples[0].ID) == sanitize(samples[1].ID) {
		t.Fatalf("colliding sanitized IDs were not deduplicated: %q vs %q", samples[0].ID, samples[1].ID)
	}
}

type toolCallingModel struct {
	calls int
}

func (m *toolCallingModel) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	m.calls++
	cur := m.calls
	last := req.Messages[len(req.Messages)-1]
	lastText := ""
	for _, p := range last.Parts {
		lastText += p.Text
	}
	return func(yield func(llm.Event, error) bool) {
		if cur == 1 {
			// Ask find_files + read_file in Survey turn 1 of the offline patch review.
			for _, ev := range []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "t1", Name: "find_files"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{"glob":"**/*"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "t2", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{"path":"handler.go"}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			} {
				if !yield(ev, nil) {
					return
				}
			}
			return
		}
		// Inspect tool results returned to model: must NOT leak CWD repo files like aacr_bench.go!
		for _, p := range last.Parts {
			if p.ToolResult != nil && strings.Contains(p.ToolResult.Content, "aacr_bench.go") {
				yield(llm.Event{}, os.ErrPermission)
				return
			}
		}
		switch {
		case strings.Contains(lastText, "plan the review"):
			yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"handler","focus":"handler.go","questions":["ok?"]}]}`}, nil)
		case strings.Contains(lastText, "review direction"):
			yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"findings":[]}`}, nil)
		default:
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "survey summary"}, nil)
		}
		yield(llm.Event{Kind: llm.EventDone, StopReason: "end_turn"}, nil)
	}
}

func TestAACROfflinePatchIsolatesRepoFromCWD(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-git-config"))
	sample := AACRSample{
		ID:   "isolated-patch",
		Repo: "example/isolated",
		Patch: strings.Join([]string{
			"diff --git a/handler.go b/handler.go",
			"--- a/handler.go",
			"+++ b/handler.go",
			"@@ -1,1 +1,3 @@",
			" package app",
			"+func Handle() {}",
			"+// ok",
		}, "\n") + "\n",
		Comments: []AACRComment{{ID: "A1", Path: "handler.go", StartLine: 2, EndLine: 2, Summary: "check"}},
	}
	model := &toolCallingModel{}
	rep, err := runAACRSample(t.Context(), sample, "", "fake", t.TempDir(), review.Options{
		Client: model, Model: "fake", Plan: "groups",
	}, store.LogSettings{})
	if err != nil {
		t.Fatalf("offline patch run failed (possible CWD repo leak): %v", err)
	}
	if model.calls != 4 || rep.Error != "" {
		t.Fatalf("expected 4 calls (2 survey + planner + direction) with clean isolated tools, calls=%d err=%q", model.calls, rep.Error)
	}
}

func TestAACRLocalRepoMissingCommitsFallsBackToPatchAndPureGitNormalizesBPrefix(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-git-config"))

	// Create a real local git repo with one commit.
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd, err := gitx.Command(t.Context(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet", "--template=")
	if err := os.WriteFile(filepath.Join(repo, "hit.go"), []byte("package p\nconst V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("-c", "user.name=T", "-c", "user.email=t@e.test", "commit", "--quiet", "-m", "base")
	base := runGit("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "hit.go"), []byte("package p\nconst V = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("-c", "user.name=T", "-c", "user.email=t@e.test", "commit", "--quiet", "-m", "head")
	head := runGit("rev-parse", "HEAD")

	// 1. Pure-git sample (no inline patch) with "b/hit.go" expected path must normalize against real diff!
	pureGitSample := AACRSample{
		ID:        "pure-git-b-prefix",
		LocalRepo: repo,
		Base:      base,
		Head:      head,
		Comments:  []AACRComment{{ID: "G1", Path: "b/hit.go", StartLine: 2, EndLine: 2, Summary: "bug"}},
	}
	rep, err := runAACRSample(t.Context(), pureGitSample, "", "fake", t.TempDir(), review.Options{
		Client: fixtureModel{text: `{"assessment":{"verdict":"changes-requested","summary":"bug","direction":""},"findings":[{"kind":"bug","severity":"error","path":"hit.go","start_line":2,"end_line":2,"title":"Bug","scenario":"s","evidence":[{"path":"hit.go","start_line":2,"end_line":2,"note":"n"}]}]}`},
		Model:  "fake", Plan: "groups",
	}, store.LogSettings{})
	if err != nil {
		t.Fatalf("pure-git AACR run failed: %v", err)
	}
	if rep.MatchedExpected != 1 || rep.Precision != 1.0 || rep.Recall != 1.0 {
		t.Fatalf("b/ prefix was not normalized against git diff: %+v", rep)
	}

	// Legacy local exports can use Git refs. Pin their commits before entering
	// the private snapshot, which deliberately has no refs of its own.
	runGit("tag", "baseline", base)
	named := pureGitSample
	named.Base, named.Head = "refs/tags/baseline", "HEAD"
	namedReport, err := runAACRSample(t.Context(), named, "", "fake", t.TempDir(), review.Options{
		Client: fixtureModel{text: `{"findings":[]}`}, Model: "fake", Plan: "survey",
	}, store.LogSettings{})
	if err != nil || namedReport.Base != base || namedReport.Head != head || namedReport.TotalExpected != 1 {
		t.Fatalf("local revisions not pinned: base=%q head=%q error=%v", namedReport.Base, namedReport.Head, err)
	}

	// 2. Local repo missing Base/Head commits with inline Patch must fall back to Patch instead of failing!
	fallbackSample := AACRSample{
		ID:        "missing-sha-fallback",
		LocalRepo: repo,
		Base:      "0000000000000000000000000000000000000001",
		Head:      "0000000000000000000000000000000000000002",
		Patch:     "diff --git a/patch.go b/patch.go\n--- a/patch.go\n+++ b/patch.go\n@@ -1,1 +1,2 @@\n package p\n+const X = 1\n",
		Comments:  []AACRComment{{ID: "P1", Path: "patch.go", StartLine: 2, EndLine: 2, Summary: "bug"}},
	}
	rep2, err := runAACRSample(t.Context(), fallbackSample, "", "fake", t.TempDir(), review.Options{
		Client: fixtureModel{text: `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"findings":[]}`},
		Model:  "fake", Plan: "groups",
	}, store.LogSettings{})
	if err != nil {
		t.Fatalf("missing-SHA inline-patch fallback failed: %v", err)
	}
	if rep2.TotalExpected != 1 {
		t.Fatalf("expected TotalExpected=1, got %+v", rep2)
	}

	// 3. Pre-runCase failure preserves TotalExpected and writes report.json, and CompareSuites tracks duplicates.
	failOut := filepath.Join(t.TempDir(), "fail-out")
	failSample := AACRSample{
		ID:       "bad-repo",
		Repo:     filepath.Join(t.TempDir(), "does-not-exist"),
		Base:     "aaa",
		Head:     "bbb",
		Comments: []AACRComment{{ID: "E1", Path: "a.go", StartLine: 1, EndLine: 1, Summary: "x"}},
	}
	failRep, failErr := runAACRSample(t.Context(), failSample, "", "fake", failOut, review.Options{
		Client: fixtureModel{text: `{}`}, Model: "fake", Plan: "groups",
	}, store.LogSettings{})
	if failErr == nil {
		t.Fatal("expected error for missing repo without patch")
	}
	if failRep.TotalExpected != 1 || failRep.Error == "" {
		t.Fatalf("failure report lost TotalExpected denominator: %+v", failRep)
	}
	if _, err := os.Stat(filepath.Join(failOut, "report.json")); err != nil {
		t.Fatalf("failure report did not write report.json: %v", err)
	}

	dupSuite := AggregateSuite("test", "", "m", "", "groups", review.Experiments{}, []Report{
		{Case: "dup-case", TotalExpected: 1, MatchedExpected: 1, TotalActual: 1},
		{Case: "dup-case", TotalExpected: 1, MatchedExpected: 0, TotalActual: 1},
	})
	cmp := CompareSuites("a", "b", dupSuite, dupSuite)
	if len(cmp.DuplicateInA) != 1 || cmp.PairedCases != 1 || cmp.Baseline.MatchedExpected != 1 {
		t.Fatalf("CompareSuites should keep first occurrence and record duplicate: %+v", cmp)
	}
}

func TestAACRR2Hardening(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-git-config"))

	// 1. Empty wrapper JSON array must error instead of falling back to single-sample parse.
	emptyWrapper := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyWrapper, []byte(`{"samples":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAACRSamples(emptyWrapper); err == nil {
		t.Fatal("expected error for empty wrapped samples array")
	}

	// 2. Patch lacking diff --git headers (0 parsed files) must return an error.
	badPatchSample := AACRSample{
		ID:    "no-diff-header",
		Patch: "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-old\n+new\n",
	}
	if _, err := badPatchSample.ToCase(""); err == nil {
		t.Fatal("ToCase should error when inline patch parses 0 files")
	}
	if _, _, err := BuildOfflineInputFromAACR(t.Context(), badPatchSample); err == nil {
		t.Fatal("BuildOfflineInputFromAACR should error when inline patch parses 0 files")
	}

	// 3. Unbounded hunk line numbers must error instead of OOMing during synthesis.
	hugeLineSample := AACRSample{
		ID: "huge-line",
		Patch: strings.Join([]string{
			"diff --git a/big.go b/big.go",
			"--- a/big.go",
			"+++ b/big.go",
			"@@ -1,1 +9999999,1 @@",
			"-old",
			"+new",
		}, "\n") + "\n",
	}
	hugeLineSample.LocalRepo, hugeLineSample.Base, hugeLineSample.Head = t.TempDir(), "HEAD^", "HEAD"
	out := t.TempDir()
	failed, err := runAACRSample(t.Context(), hugeLineSample, "", "fake", out, review.Options{}, store.LogSettings{})
	if err == nil || !strings.Contains(err.Error(), "synthesis limit") || failed.Error != err.Error() {
		t.Fatalf("expected patch synthesis error, got %v", err)
	}
	saved, err := loadSuiteOrReport(out)
	if err != nil || !strings.Contains(failed.SnapshotWarning, "offline snapshot unavailable") ||
		saved.Cases[0].SnapshotWarning != failed.SnapshotWarning || saved.Cases[0].Error != failed.Error {
		t.Fatalf("lost the original snapshot or fallback error: %q %v", failed.SnapshotWarning, err)
	}

	// 4. Renamed file removes OldPath from temp head worktree, and sensitive/lockfile paths are excluded.
	renameAndSecret := AACRSample{
		ID: "rename-and-secret",
		Patch: strings.Join([]string{
			"diff --git a/old.go b/new.go",
			"similarity index 80%",
			"rename from old.go",
			"rename to new.go",
			"--- a/old.go",
			"+++ b/new.go",
			"@@ -1,1 +1,2 @@",
			" package p",
			"+var renamed = true",
			"diff --git a/.env b/.env",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/.env",
			"@@ -0,0 +1,1 @@",
			"+API_SECRET=topsecret",
			"diff --git a/package-lock.json b/package-lock.json",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/package-lock.json",
			"@@ -0,0 +1,1 @@",
			"+{}",
		}, "\n") + "\n",
	}
	input, cleanup, err := BuildOfflineInputFromAACR(t.Context(), renameAndSecret)
	if err != nil {
		t.Fatalf("BuildOfflineInputFromAACR failed: %v", err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(input.RepoDir, "old.go")); !os.IsNotExist(err) {
		t.Fatalf("renamed OldPath old.go still present in head worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(input.RepoDir, "new.go")); err != nil {
		t.Fatalf("renamed new.go missing in head worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(input.RepoDir, ".env")); !os.IsNotExist(err) {
		t.Fatalf("sensitive .env must never be written to offline temp worktree: %v", err)
	}
	if len(input.Diff.Reviewed()) != 1 || input.Diff.Reviewed()[0].Path != "new.go" {
		t.Fatalf("expected only new.go reviewed after sensitive/lockfile exclusions, got %+v", input.Diff.Reviewed())
	}
	if len(input.SensitivePaths()) != 1 || input.SensitivePaths()[0] != ".env" {
		t.Fatalf("expected .env in SensitivePaths, got %+v", input.SensitivePaths())
	}

	// 5. AggregateSuite sums legacy string Duration when DurationMs is 0.
	legacySuite := AggregateSuite("legacy", "", "m", "", "groups", review.Experiments{}, []Report{
		{Case: "c1", Duration: "1.5s"},
		{Case: "c2", Duration: "500ms"},
	})
	if legacySuite.Metrics.DurationMs != 2000 {
		t.Fatalf("AggregateSuite expected 2000ms from legacy Duration strings, got %d", legacySuite.Metrics.DurationMs)
	}
}
