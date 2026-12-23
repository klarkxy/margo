package main

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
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
		Client: fixtureModel{text: `{"assessment":{"verdict":"changes-requested","summary":"panic","direction":""},"findings":[{"kind":"bug","severity":"high","path":"handler.go","start_line":3,"end_line":3,"title":"Panic in handler","scenario":"panics on call","evidence":[{"path":"handler.go","start_line":3,"end_line":3,"note":"panic call"}]}]}`},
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
		"github.com/klarkxy/margo/internal/github",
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
