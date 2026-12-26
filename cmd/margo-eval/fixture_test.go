package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestLocalCaseReports(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-git-config"))
	t.Setenv("GIT_AUTHOR_DATE", "2025-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2025-01-01T00:00:00Z")
	repo := t.TempDir()
	gitFixture := func(args ...string) string {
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
	gitFixture("init", "--quiet", "--template=")
	commit := func(message, value string) string {
		for path, name := range map[string]string{"hit.go": "Hit", "miss.go": "Miss", "known.go": "Known"} {
			data := fmt.Sprintf("package fixture\n\nconst %s = %s\n", name, value)
			if err := os.WriteFile(filepath.Join(repo, path), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitFixture("add", ".")
		gitFixture("-c", "user.name=Eval Fixture", "-c", "user.email=fixture@example.test", "commit", "--quiet", "-m", message)
		return gitFixture("rev-parse", "HEAD")
	}
	base, head := commit("base", "1"), commit("head", "2")
	gitFixture("checkout", "--quiet", "--detach", base)
	casePath := filepath.Join(t.TempDir(), "fixture.json")
	data := fmt.Sprintf(`{
		"name": "local-fixture",
		"repo": %q,
		"base": %q,
		"head": %q,
		"expected": [
			{"id": "E1", "path": "hit.go", "start_line": 3, "end_line": 3},
			{"id": "E2", "path": "miss.go", "start_line": 3, "end_line": 3}
		],
		"known_false": [
			{"id": "K1", "path": "known.go", "start_line": 3, "end_line": 3}
		]
	}`, repo, base, head)
	if err := os.WriteFile(casePath, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	evalCase, err := loadCase(casePath)
	if err != nil {
		t.Fatal(err)
	}

	runFixture := func(t *testing.T, model fixtureModel) (Report, string, error) {
		t.Helper()
		outDir := filepath.Join(t.TempDir(), "reports")
		_, _, runErr := runCase(t.Context(), evalCase, evalCase.Repo, "fake", outDir, review.Options{
			Client: model, Model: "fake", Plan: "groups",
		}, store.LogSettings{})
		readReport := func(name string) []byte {
			t.Helper()
			data, err := os.ReadFile(filepath.Join(outDir, name))
			if err != nil {
				t.Fatalf("%v (eval error: %v)", err, runErr)
			}
			return data
		}
		var report Report
		if err := json.Unmarshal(readReport("report.json"), &report); err != nil {
			t.Fatal(err)
		}
		return report, string(readReport("report.md")), runErr
	}

	t.Run("hit, false positive, and miss", func(t *testing.T) {
		report, markdown, err := runFixture(t, fixtureModel{text: `{"findings":[
			{"kind":"bug","severity":"warning","path":"hit.go","start_line":3,"end_line":3,"title":"Expected finding","scenario":"scenario","evidence":[{"path":"hit.go","start_line":3,"end_line":3,"note":"note"}],"example":"example","fix":"fix"},
			{"kind":"bug","severity":"warning","path":"known.go","start_line":3,"end_line":3,"title":"Known false positive","scenario":"scenario","evidence":[{"path":"known.go","start_line":3,"end_line":3,"note":"note"}],"example":"example","fix":"fix"}
		]}`})
		if err != nil {
			t.Fatal(err)
		}
		if report.Error != "" || len(report.Failures) != 0 || report.Case != "local-fixture" {
			t.Fatalf("unexpected report metadata: %+v", report)
		}
		if report.TotalActual != 2 || report.MatchedExpected != 1 || report.TotalExpected != 2 || report.KnownFalseTotal != 1 || len(report.UnmatchedActual) != 0 {
			t.Fatalf("unexpected report totals: %+v", report)
		}
		if len(report.Expected) != 2 {
			t.Fatalf("unexpected expected findings: %+v", report.Expected)
		}
		hit, miss := report.Expected[0], report.Expected[1]
		if hit.ID != "E1" || hit.Status != "auto-matched" || hit.Matched == nil || hit.Matched.Title != "Expected finding" {
			t.Fatalf("expected hit: %+v", hit)
		}
		if miss.ID != "E2" || miss.Status != "MISSED" || miss.Matched != nil {
			t.Fatalf("expected miss: %+v", miss)
		}
		if len(report.KnownFalseHits) != 1 || report.KnownFalseHits[0].KnownID != "K1" || report.KnownFalseHits[0].Title != "Known false positive" {
			t.Fatalf("expected known false positive: %+v", report.KnownFalseHits)
		}
		for _, row := range []string{
			fmt.Sprintf("| E1 | hit.go:3-3 | %s Expected finding | 3-3 | auto-matched |", hit.Matched.ID),
			"| E2 | miss.go:3-3 |  |  | MISSED |",
			fmt.Sprintf("| K1 | known.go:3-3 | %s | Known false positive | 3-3 |", report.KnownFalseHits[0].ActualID),
		} {
			if !strings.Contains(markdown, row) {
				t.Errorf("report.md missing %q\n%s", row, markdown)
			}
		}
	})

	t.Run("planner omitted usage", func(t *testing.T) {
		r, markdown, err := runFixture(t, fixtureModel{text: `{"findings":[]}`, omitPlannerUsage: true})
		if err != nil || r.Coverage != store.CoverageComplete || r.TotalTokens <= 0 || len(r.Agents) < 3 {
			t.Fatalf("expected a successful review with some usage: %v, coverage=%q tokens=%d", err, r.Coverage, r.TotalTokens)
		}
		suite := AggregateSuite("test", "", r.Model, r.Effort, r.Plan, r.Experiments, []Report{r})
		if err := validatePair(suite, suite); err == nil || !strings.Contains(err.Error(), "missing input usage") || !strings.Contains(markdown, "missing input usage") {
			t.Fatalf("incomplete usage must be diagnosed: %v", err)
		}
	})

	t.Run("review error", func(t *testing.T) {
		modelErr := errors.New("scripted model failure")
		report, markdown, err := runFixture(t, fixtureModel{err: modelErr})
		if !errors.Is(err, modelErr) {
			t.Fatalf("eval error = %v, want %v", err, modelErr)
		}
		if report.Error != err.Error() || len(report.Failures) != 1 {
			t.Errorf("report.json did not record the review failure: %+v", report)
		}
		if !strings.Contains(markdown, "- error: "+err.Error()) {
			t.Errorf("report.md did not record the review error:\n%s", markdown)
		}
	})
}

type fixtureModel struct {
	text             string
	err              error
	omitPlannerUsage bool
}

func (m fixtureModel) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	lastText := ""
	if len(req.Messages) > 0 {
		for _, p := range req.Messages[len(req.Messages)-1].Parts {
			lastText += p.Text
		}
	}
	return func(yield func(llm.Event, error) bool) {
		if m.err != nil {
			yield(llm.Event{}, m.err)
			return
		}
		out := "survey summary"
		switch {
		case strings.Contains(lastText, "plan the review"):
			out = `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"fixture","focus":"all","questions":["ok?"]}]}`
		case strings.Contains(lastText, "review direction"):
			out = m.text
		}
		if !yield(llm.Event{Kind: llm.EventTextDelta, Text: out}, nil) {
			return
		}
		if !m.omitPlannerUsage || !strings.Contains(lastText, "plan the review") {
			if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}}, nil) {
				return
			}
		}
		yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
	}
}
