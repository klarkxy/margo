package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func comparisonFixture(name, verdict string, checkpoint bool) Report {
	c := Case{Name: name, Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40), Expected: []Expected{{ID: "a", Path: "a.go", StartLine: 20, EndLine: 21}}}
	r := buildReport(c, "model", "low", "survey", time.Second, review.Result{
		Assessment: &finding.Assessment{Verdict: verdict},
		Findings:   []finding.Finding{{ID: "x", Path: "a.go", StartLine: 21, EndLine: 21}},
		Agents: []review.AgentReport{
			{Kind: "planner", Stats: agent.Stats{Turns: 1}},
			{Kind: "reviewer", Stats: agent.Stats{Turns: 5, SearchCheckpointFired: checkpoint}},
			{Kind: "survey", Stats: agent.Stats{Turns: 1}},
		},
		Usage: llm.Usage{UncachedInput: 10, CacheRead: 30, Output: 12, Reasoning: 5},
	})
	r.InputKind, r.MergeBase, r.ReviewedFiles, r.Coverage = gitInput, r.Base, 2, store.CoverageComplete
	if checkpoint {
		r.Experiments.SearchCheckpointRounds = 4
	}
	return r
}

func comparisonSuite(reports ...Report) SuiteReport {
	var exp review.Experiments
	if len(reports) > 0 {
		exp = reports[0].Experiments
	}
	return AggregateSuite("test", "", "model", "low", "survey", exp, reports)
}

func TestPairedVerdictsTurnsAndCheckpoints(t *testing.T) {
	base := comparisonSuite(comparisonFixture("a", "approved", false), comparisonFixture("b", "approved", false), comparisonFixture("old", "", false))
	b := comparisonFixture("b", "needs-decision", true)
	b.Agents[1].Stats.Turns = 9
	b.Agents = append(b.Agents, review.AgentReport{Kind: "reviewer", Stats: agent.Stats{Turns: 8, SearchCheckpointFired: true}})
	control := comparisonFixture("old", "approved", true)
	control.Agents[1].Stats.SearchCheckpointFired = false
	treatment := comparisonSuite(b, control, comparisonFixture("a", "approved", true))
	if err := validatePair(base, treatment); err != nil {
		t.Fatal(err)
	}
	c := CompareSuites("base", "checkpoint", base, treatment)
	if c.ComparableVerdicts != 2 || c.MatchingVerdicts != 1 || c.Cases[1].VerdictB != "needs-decision" {
		t.Fatalf("incorrect verdict denominator or pairing: %+v", c)
	}
	if c.Baseline.TotalTurns != 21 || c.Treatment.TotalTurns != 33 || c.Delta.TotalTurns != 12 ||
		c.Delta.SearchCheckpoints != 3 || c.Cases[1].Treatment.SearchCheckpoints != 2 || c.Cases[2].Treatment.SearchCheckpoints != 0 {
		t.Fatalf("incorrect activity totals: %+v", c)
	}
	if c.Treatment.TotalTokens != 156 || c.Treatment.CacheHitRate != 0.75 || c.Treatment.ReasoningTokens != 15 {
		t.Fatalf("usage must not double-count reasoning: %+v", c.Treatment)
	}
	for _, want := range []string{"matching planner verdicts: 1/2", "| Agent turns | 21 | 33 | +12 |", "| Agents firing a search checkpoint | 0 | 3 | +3 |"} {
		if !strings.Contains(RenderComparisonMarkdown(c), want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestStrictPairsRejectIncompatibleOrPartialReports(t *testing.T) {
	base := comparisonSuite(comparisonFixture("a", "approved", false))
	for name, mutate := range map[string]func(*Report){
		"identity":         func(r *Report) { r.Case = "b" },
		"head":             func(r *Report) { r.Head = "abcdef2" },
		"base":             func(r *Report) { r.Base = "" },
		"model":            func(r *Report) { r.Model = "other" },
		"effort":           func(r *Report) { r.Effort = "high" },
		"plan":             func(r *Report) { r.Plan = "other" },
		"experiment":       func(r *Report) { r.Experiments.ReasoningFirst = true },
		"label":            func(r *Report) { r.Expected[0].Path = "b.go" },
		"known negatives":  func(r *Report) { r.KnownFalseTotal++ },
		"count":            func(r *Report) { r.MatchedExpected++ },
		"error":            func(r *Report) { r.Error = "failed" },
		"agent":            func(r *Report) { r.Agents[0].Failed = true },
		"partial":          func(r *Report) { r.IncompleteDirections = []string{"d:2"} },
		"timeout":          func(r *Report) { r.TimedOut = true },
		"fail-open filter": func(r *Report) { r.FilterReport = &review.ConservativeFilterReport{Enabled: true, Error: "fail open"} },
		"failure":          func(r *Report) { r.Failures = []review.Failure{{Agent: "planner"}} },
	} {
		t.Run(name, func(t *testing.T) {
			s := comparisonSuite(comparisonFixture("a", "approved", true))
			mutate(&s.Cases[0])
			if validatePair(base, s) == nil {
				t.Fatal("accepted mismatched or incomplete reports")
			}
		})
	}
	dup := comparisonSuite(base.Cases[0], base.Cases[0])
	if validatePair(dup, dup) == nil || validatePair(base, comparisonSuite()) == nil {
		t.Fatal("accepted missing or duplicate cases")
	}
}

func TestStrictAccountingAndPlannerEvidence(t *testing.T) {
	r := comparisonFixture("case", "approved", false)
	base := comparisonSuite(r)
	for name, mutate := range map[string]func(*Report){
		"inflated actual":          func(x *Report) { x.TotalActual = 40 },
		"unmatched not counted":    func(x *Report) { x.UnmatchedActual = []UnmatchedActual{{Finding: finding.Finding{ID: "extra"}}} },
		"partial agents":           func(x *Report) { x.Agents = x.Agents[:2] },
		"inconsistent latency":     func(x *Report) { x.DurationMs++ },
		"missing agents":           func(x *Report) { x.Agents = nil },
		"missing turns":            func(x *Report) { x.Agents[0].Stats.Turns = 0 },
		"zero usage on active run": func(x *Report) { x.Usage = llmUsage{}; x.TotalTokens = 0 },
		"output only":              func(x *Report) { x.Usage = llmUsage{Output: 12}; x.TotalTokens = 12 },
		"disabled checkpoint":      func(x *Report) { x.Agents[1].Stats.SearchCheckpointFired = true },
		"planner checkpoint": func(x *Report) {
			x.Experiments.SearchCheckpointRounds = 1
			x.Agents[0].Stats.Turns = 3
			x.Agents[0].Stats.SearchCheckpointFired = true
		},
		"single file checkpoint": func(x *Report) {
			x.Experiments.SearchCheckpointRounds = 2
			x.ReviewedFiles = 1
			x.Agents[1].Stats.SearchCheckpointFired = true
		},
		"too few turns": func(x *Report) {
			x.Experiments.SearchCheckpointRounds = 8
			x.Agents[1].Stats.SearchCheckpointFired = true
		},
		"negative cost":     func(x *Report) { x.Usage.CacheWrite = -1 },
		"negative duration": func(x *Report) { x.DurationMs = -1 },
		"wrong token total": func(x *Report) { x.TotalTokens++ },
	} {
		t.Run(name, func(t *testing.T) {
			bad := comparisonFixture("case", "approved", false)
			mutate(&bad)
			// Both reports may have been produced by the same faulty exporter.
			s := comparisonSuite(bad)
			if err := validatePair(s, s); err == nil {
				t.Fatal("accepted invalid measurement")
			}
		})
	}
	r.KnownFalseHits = []KnownFalseHit{{KnownID: "K1", ActualID: "k1"}, {KnownID: "K1", ActualID: "k2"}}
	r.KnownFalseTotal = 1
	r.TotalActual += 2
	dup := comparisonSuite(r)
	if err := validatePair(dup, dup); err != nil || dup.Metrics.KnownFalseHits != 1 {
		t.Fatalf("two reports of the same negative: %+v %v", dup.Metrics, err)
	}
	for _, kind := range []string{"survey", "reviewer"} {
		other := comparisonFixture("case", "approved", false)
		other.Agents[0].Kind = kind
		cmp := CompareSuites("a", "b", base, comparisonSuite(other))
		if cmp.ComparableVerdicts != 0 || cmp.MatchingVerdicts != 0 {
			t.Fatalf("counted a verdict with no planner: %+v", cmp)
		}
	}
}

func TestStrictFilterMeasurements(t *testing.T) {
	r := comparisonFixture("case", "approved", false)
	r.Experiments.ConservativeFilter = true
	r.FilterReport = &review.ConservativeFilterReport{Enabled: true}
	check := func(valid bool) {
		t.Helper()
		s := comparisonSuite(r)
		if err := validatePair(s, s); (err == nil) != valid {
			t.Fatalf("expected valid=%v, got %v", valid, err)
		}
	}
	check(false) // A retained finding rules out zero candidates.
	r.FilterReport.EvaluatedCount, r.FilterReport.KeptCount = 1, 1
	check(false) // Missing filter agent.
	r.Agents = append(r.Agents, review.AgentReport{Kind: "filter", Stats: agent.Stats{Turns: 1}})
	check(true)
	r.FilterReport.EvaluatedCount++
	check(false)
	r.FilterReport.Removed = []review.FilteredFindingRecord{{ID: "removed"}}
	check(true)
	r.Experiments.ConservativeFilter, r.FilterReport.Enabled = false, false
	check(false)
}

func TestStrictFindingIDs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		negatives []string
		unmatched string
	}{
		{"matched and negative", []string{"x"}, "other"},
		{"matched and unmatched", []string{"other"}, "x"},
		{"negative and unmatched", []string{"same"}, "same"},
		{"repeated negative", []string{"other", "other"}, "another"},
		{"missing", []string{""}, "other"},
		{"blank", []string{"other"}, "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := comparisonFixture("case", "approved", false)
			r.KnownFalseTotal = 1
			for _, id := range tc.negatives {
				r.KnownFalseHits = append(r.KnownFalseHits, KnownFalseHit{KnownID: "K1", ActualID: id})
			}
			r.UnmatchedActual = []UnmatchedActual{{Finding: finding.Finding{ID: tc.unmatched}}}
			// Even totals inflated to include duplicate records must fail.
			r.TotalActual += len(r.KnownFalseHits) + len(r.UnmatchedActual)
			s := comparisonSuite(r)
			if err := validatePair(s, s); err == nil || !strings.Contains(err.Error(), "finding ID") {
				t.Fatalf("invalid IDs accepted or wrong failure: %v", err)
			}
		})
	}
}

func TestStrictReferenceLocations(t *testing.T) {
	r := comparisonFixture("case", "approved", false)
	for _, field := range []string{"id", "path", "start_line", "end_line"} {
		s := loadEditedReport(t, r, func(raw map[string]any) {
			delete(raw["expected"].([]any)[0].(map[string]any), field)
		})
		if validatePair(s, s) == nil {
			t.Errorf("both reports missing expected %s", field)
		}
	}
}

func TestStrictCostFieldsFromJSON(t *testing.T) {
	r := comparisonFixture("case", "approved", false)
	base := comparisonSuite(r)
	for _, field := range []string{
		"usage", "agents", "usage.uncached_input", "usage.cache_read", "usage.cache_write", "usage.output", "usage.reasoning",
		"duration_ms", "zero_usage_turns", "coverage", "reviewed_files", "known_false_total", "total_actual", "total_expected", "matched_expected",
	} {
		t.Run(field, func(t *testing.T) {
			for _, null := range []bool{false, true} {
				other := loadEditedReport(t, r, func(raw map[string]any) {
					key := field
					if k, ok := strings.CutPrefix(field, "usage."); ok {
						raw, key = raw["usage"].(map[string]any), k
					}
					if null {
						raw[key] = nil
					} else {
						delete(raw, key)
					}
				})
				if validatePair(base, other) == nil {
					t.Errorf("accepted missing measurement (null=%v)", null)
				}
			}
		})
	}
}

func TestStrictCoverageAndSuiteFailureText(t *testing.T) {
	r := comparisonFixture("case", "approved", false)
	base := comparisonSuite(r)
	for _, status := range []store.CoverageStatus{"", store.CoverageSkipped, store.CoveragePartial, store.CoverageFailed} {
		bad := r
		bad.Coverage = status
		if validatePair(base, comparisonSuite(bad)) == nil {
			t.Errorf("accepted coverage %q", status)
		}
		cmp := CompareSuites("base", "other", base, comparisonSuite(bad))
		if cmp.PairedCases != 1 || cmp.ComparableVerdicts != 0 || cmp.MatchingVerdicts != 0 {
			t.Errorf("invalid diagnostic agreement for coverage %q: %d/%d", status, cmp.MatchingVerdicts, cmp.ComparableVerdicts)
		}
	}
	filter := r
	filter.Case = "filter"
	filter.FilterReport = &review.ConservativeFilterReport{Enabled: true, Error: "invalid | result\nkept candidates"}
	top := filter
	top.Case = "top"
	top.Error = "top-level error"
	timed := r
	timed.Case = "timeout"
	timed.TimedOut = true
	suite := comparisonSuite(filter, top, timed, r)
	if suite.ErrorCases != 3 {
		t.Fatalf("incomplete cases: %d", suite.ErrorCases)
	}
	out := t.TempDir()
	if err := WriteSuiteReports(out, suite); err != nil {
		t.Fatal(err)
	}
	md, err := os.ReadFile(filepath.Join(out, "suite.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"incomplete cases: 3", `filter: invalid \| result kept candidates`, "top-level error", "timed out"} {
		if !strings.Contains(string(md), msg) {
			t.Errorf("missing %q in %s", msg, md)
		}
	}
}

func TestStrictCompareCLI(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	r := comparisonFixture("a", "approved", false)
	if err := writeReports(a, r); err != nil {
		t.Fatal(err)
	}
	r.Experiments.ReasoningFirst = true
	if err := writeReports(b, r); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"compare", a, b, "--strict", "--out", filepath.Join(t.TempDir(), "ok")}); code != 0 {
		t.Fatalf("valid run failed: %d", code)
	}
	r.TimedOut = true
	if err := writeReports(b, r); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"compare", a, b, "--strict", "--out", filepath.Join(t.TempDir(), "bad")}); code == 0 {
		t.Fatal("timeout passed strict comparison")
	}
	if code := run([]string{"compare", a, b, "--out", filepath.Join(t.TempDir(), "inspect")}); code != 0 {
		t.Fatal("default diagnostic mode should still emit partial metrics")
	}
}
