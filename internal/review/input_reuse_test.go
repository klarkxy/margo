package review

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestReuseOnlyChecklistFromInheritedSurveyTask(t *testing.T) {
	input := &source.ReviewInput{Diff: &diff.Set{Files: []*diff.File{
		{Path: "api/server.go", Status: diff.StatusModified, Added: 3},
		{Path: "api/client.go", Status: diff.StatusModified, Added: 2},
	}}}
	common := BuildCommon(input, "en")
	files := input.Diff.Reviewed()
	d := Direction{Name: "core", Focus: "check api/server.go"}
	snap := newChecklistSnapshot(t.Context(), input, false, DefaultChecklistByteCap)
	full := snap.RenderDirectionSection(d, files)
	if !strings.Contains(full, "# Go review checklist") {
		t.Fatal("missing concrete checklist")
	}
	survey := surveyTaskForOpts(common, Options{Input: input}, snap)
	history := syntheticSurveyHistory(common, survey, "summary")
	frozen := agent.CloneMessagesWithCacheMarks(history, agent.ExtractCacheMarks(history))
	short := snap.directionChecklistForHistory(d, files, history)
	if !strings.Contains(short, inheritedChecklistInstructions) || len(short) >= len(full) {
		t.Fatalf("did not reuse checklist: %s", short)
	}
	t.Logf("Go checklist bytes per direction: %d -> %d", len(full), len(short))
	if !reflect.DeepEqual(frozen, history) {
		t.Fatal("mutated inherited survey prefix")
	}
	// Matching text in a diff or assistant response alone is insufficient.
	for _, h := range [][]llm.Message{nil, history[:1], syntheticSurveyHistory(CommonPrompts{Change: survey}, "other", survey), syntheticSurveyHistory(common, survey[:len(survey)/2], "summary")} {
		if got := snap.directionChecklistForHistory(d, files, h); got != full {
			t.Fatalf("lost checklist: %q", got)
		}
	}
	input.Diff.Files = append(input.Diff.Files, &diff.File{Path: "schema.sql", Status: diff.StatusModified, Added: 1})
	snap = newChecklistSnapshot(t.Context(), input, false, DefaultChecklistByteCap)
	history = syntheticSurveyHistory(common, surveyTaskForOpts(common, Options{Input: input}, snap), "summary")
	gotMulti := snap.directionChecklistForHistory(d, input.Diff.Reviewed(), history)
	if !strings.Contains(gotMulti, "# Go review checklist") || strings.Contains(gotMulti, "SQL and migration review") || len(gotMulti) >= len(full) {
		t.Fatalf("multi-language direction should abbreviate covered Go checklist without repeating body or SQL: %q", gotMulti)
	}
	// If Survey truncated/omitted the checklist, the direction must retain its full body.
	tightSnap := newChecklistSnapshot(t.Context(), input, false, 300)
	tightHistory := syntheticSurveyHistory(common, surveyTaskForOpts(common, Options{Input: input}, tightSnap), "summary")
	if got := snap.directionChecklistForHistory(d, input.Diff.Reviewed(), tightHistory); got != full {
		t.Fatalf("omitted survey checklist must retain full focused checklist: %q", got)
	}
}

func TestPlannerHintsRequireVerbatimTaskMatch(t *testing.T) {
	hints := strings.Repeat("Coordinated symbol changes.\n", 16)
	history := syntheticSurveyHistory(CommonPrompts{}, surveyTask(hints, "", store.TurnLimits{Max: 16}, nil), "ready")
	if short := plannerHints(hints, history); len(short) >= len(hints) || !strings.Contains(short, "survey task") {
		t.Fatal(short)
	}
	if got := plannerHints(hints+"updated", history); got != hints+"updated" {
		t.Fatal(got)
	}
	if plannerHints("short", history) != "short" || plannerHints(hints, nil) != hints {
		t.Fatal("unexpected hint replacement")
	}
}

func TestPromptReuseSeparatesNewInputWithoutChangingUsage(t *testing.T) {
	obs := &AgentMetricsCollector{}
	events := []agent.TurnEvent{
		{Turn: 1, Usage: llm.Usage{UncachedInput: 60, CacheRead: 30, CacheWrite: 10}},
		{Turn: 2, Usage: llm.Usage{UncachedInput: 900, CacheRead: 100}},
		{Turn: 3, Usage: llm.Usage{UncachedInput: 50, CacheRead: 1050}},
		{Turn: 4, Usage: llm.Usage{UncachedInput: 300, CacheRead: 100}},
		{Turn: 5, EstimatedPromptTokens: 700},
		{Turn: 6, Usage: llm.Usage{UncachedInput: 10, CacheRead: 590}},
		{Turn: 9, Usage: llm.Usage{UncachedInput: 150, CacheWrite: 50}},
	}
	var total llm.Usage
	for _, e := range events {
		obs.OnTurn(e)
		total.Add(e.Usage)
	}
	snap := obs.snapshot()
	want := PromptReuse{First: InputBucket{100, 30}, PriorSized: InputBucket{1500, 1200}, Growth: InputBucket{1000, 50}, Unpaired: InputBucket{800, 590}}
	if got := snap.metrics.PromptReuse; got != want || snap.usage != total {
		t.Fatalf("breakdown=%+v, usage=%+v", got, snap.usage)
	}
	data, err := json.Marshal(snap.metrics)
	if err != nil || !strings.Contains(string(data), `"prior_sized":{"input":1500,"cache_read":1200}`) {
		t.Fatalf("missing breakdown: %s %v", data, err)
	}
	resumed := &AgentMetricsCollector{}
	resumed.OnTurn(agent.TurnEvent{Turn: 17, Usage: llm.Usage{UncachedInput: 123}})
	if got := resumed.snapshot().metrics.PromptReuse; got.First.Input != 0 || got.Unpaired.Input != 123 {
		t.Fatal(got)
	}
}
