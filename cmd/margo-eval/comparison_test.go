package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

func comparisonFixture(name, verdict string, checkpoint bool) Report {
	c := Case{Name: name, Base: "1234567", Head: "abcdef1", Expected: []Expected{{ID: "a", Path: "a.go", StartLine: 20, EndLine: 21}}}
	r := buildReport(c, "model", "low", "survey", time.Second, review.Result{
		Assessment: &finding.Assessment{Verdict: verdict},
		Findings:   []finding.Finding{{ID: "x", Path: "a.go", StartLine: 21, EndLine: 21}},
		Agents: []review.AgentReport{
			{Kind: "planner", Stats: agent.Stats{Turns: 1}},
			{Kind: "reviewer", Stats: agent.Stats{Turns: 6, SearchCheckpointFired: checkpoint}},
		},
		Usage: llm.Usage{UncachedInput: 10, CacheRead: 30, Output: 12, Reasoning: 5},
	})
	if checkpoint {
		r.Experiments.SearchCheckpointRounds = 5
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
	b.Agents[1].Stats.Turns = 10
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
