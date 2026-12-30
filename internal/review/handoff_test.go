package review

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func largeCitedSurvey(common CommonPrompts) agent.Result {
	survey := agent.Result{Text: "See a.go and b.go for the two call sites.", Messages: []llm.Message{{Role: "user", Parts: surveyInitialParts(common, "task")}}}
	add := func(id, tool, args, content string) {
		survey.Messages = append(survey.Messages,
			llm.Message{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "same-endpoint only", Signature: "opaque"}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: tool, Args: json.RawMessage(args)}},
			}},
			llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: content}}}},
		)
	}
	add("one", "read_file", `{"path":"a.go"}`, "a.go (lines 1-1 of 1)\n    1  first-source "+strings.Repeat("content ", 1500)+"\n")
	add("two", "grep", `{"pattern":"noise"}`, strings.Repeat("noise ", 70_000))
	add("three", "read_file", `{"path":"b.go"}`, "b.go (lines 1-1 of 1)\n    1  second-source\n")
	survey.Messages = append(survey.Messages, llm.TextMessage("assistant", survey.Text))
	return survey
}

func TestWarmCompactHandoffReusesOnlyCompleteHomeTurns(t *testing.T) {
	opts := Options{Model: "home", ContextWindow: 256_000, surveyTaskText: "task"}
	common := CommonPrompts{Repository: "repo", Change: "diff"}
	survey := largeCitedSurvey(common)
	history, full := directionHistory(opts, common, survey, 5, plannerCache{warm: true})
	if full {
		t.Fatal("oversized transcript must be compacted")
	}
	home := opts.homeEndpoint()
	warm := history(home)
	if len(warm) != 4 || !reflect.DeepEqual(warm[:3], survey.Messages[:3]) || !warm[3].Parts[0].Cache {
		t.Fatalf("expected a complete, byte-identical read turn and a cache-marked summary, length %d", len(warm))
	}
	tail := warm[3].Parts[0].Text
	if !strings.Contains(tail, survey.Text) || strings.Contains(tail, "first-source") || strings.Contains(tail, "noise") || !strings.Contains(tail, "second-source") {
		t.Fatal("cited evidence was duplicated, dropped, or polluted by raw search output")
	}
	if agent.EstimateMessagesTokens(warm) > handoffTargetMaxTokens {
		t.Fatal("handoff exceeds budget")
	}
	cold, _ := directionHistory(opts, common, survey, 5, plannerCache{})
	for _, msgs := range [][]llm.Message{history(Endpoint{Name: "overflow", ContextWindow: home.ContextWindow}), cold(home)} {
		if len(msgs) != 2 || len(msgs[1].Parts) != 1 || !strings.Contains(msgs[1].Parts[0].Text, "first-source") ||
			!strings.Contains(msgs[1].Parts[0].Text, "second-source") || strings.Contains(msgs[1].Parts[0].Text, "same-endpoint only") {
			t.Fatal("cold or overflow endpoint saw a raw turn or lost cited evidence")
		}
	}
	if end, _ := cachedSurveyPrefix(survey.Messages, []citedExcerpt{{message: 2, tokens: 3000}}, 0); end != 0 {
		t.Fatal("prefix retention must fit in the spare token budget")
	}
	survey.Messages[2].Parts[0].ToolResult.ToolUseID = "wrong"
	if end, _ := cachedSurveyPrefix(survey.Messages, []citedExcerpt{{message: 2, tokens: 3000}}, 9000); end != 0 {
		t.Fatal("unpaired tool results cannot cross the cut")
	}
}

func TestCompactHandoffRetainsAffordableBaseRead(t *testing.T) {
	summary := "Check api/types.go:105 against the base."
	narrow := "base version of api/types.go (lines 105-105 of 1000)\n  105  narrow evidence\n"
	wide := "base version of api/types.go (lines 1-1000 of 1000)\n    1  wide evidence " + strings.Repeat("data ", 14000) + "\n  105  narrow evidence\n 1000  last\n"
	for _, reverse := range []bool{false, true} {
		survey := agent.Result{Text: summary, Messages: []llm.Message{llm.TextMessage("user", "task")}}
		add := func(id, name, args, output string) {
			survey.Messages = append(survey.Messages,
				llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: id, Name: name, Args: json.RawMessage(args)}}}},
				llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: id, Content: output}}}})
		}
		direct := func() { add("a", "read_base_file", `{"path":"api/types.go","start_line":105,"end_line":105}`, narrow) }
		if !reverse {
			direct()
		}
		add("b", "read_files", `{"files":[{"path":"api/types.go","base":true}]}`, "=== [1/1] ===\n"+wide)
		if reverse {
			direct()
		}
		for _, window := range []int{32000, 256000} {
			msgs := slimSurveyHistory(CommonPrompts{}, "task", survey, window, false)
			text := msgs[1].Parts[0].Text
			if strings.Count(text, "narrow evidence") != 1 || strings.Contains(text, "wide evidence") != (window == 256000) || !strings.Contains(text, "### api/types.go (base)") || agent.EstimateMessagesTokens(msgs) > window*45/100 {
				t.Errorf("window=%d reverse=%v handoff: %.200s", window, reverse, text)
			}
		}
	}
}

func TestCompactHandoffPreservesMixedBatchAndHeadEvidence(t *testing.T) {
	raw := json.RawMessage(`{"files":[{"path":"api/types.go","base":true},{"path":"api/types.go"},{"path":"other/types.go"}]}`)
	output := "=== [1/3] ===\nbase version of api/types.go (lines 1-1 of 1)\n    1  previous " + strings.Repeat("base ", 400) + "\n" +
		"=== [2/3] ===\napi/types.go (lines 1-1 of 1)\n    1  current " + strings.Repeat("head ", 400) + "\n" +
		"=== [3/3] ===\nother/types.go (lines 1-1 of 1)\n    1  unrelated\n"
	summary := "Compare api/types.go:1 with its previous definition."
	survey := agent.Result{Text: summary, Messages: []llm.Message{
		llm.TextMessage("user", "task"),
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "batch", Name: "read_files", Args: raw}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "batch", Content: output}}}},
		llm.TextMessage("assistant", summary),
	}}
	heads := agent.BatchHeadReadWindows(raw, output)
	if len(heads) != 2 || heads[0].Base || heads[0].Path != "api/types.go" || strings.Contains(heads[0].Output, "previous") {
		t.Fatalf("base exposed as head: %+v", heads)
	}
	full := slimSurveyHistory(CommonPrompts{}, "task", survey, 256000, false)
	body := full[1].Parts[0].Text
	if len(full) != 2 || !strings.Contains(body, "### api/types.go (base)") || !strings.Contains(body, "1  previous") || !strings.Contains(body, "1  current") || strings.Contains(body, "unrelated") {
		t.Fatalf("mixed batch citation mismatch: %.160s", body)
	}
	small := slimSurveyHistory(CommonPrompts{}, "task", survey, 1800, false)
	if body := small[1].Parts[0].Text; !strings.Contains(body, "1  current") || strings.Contains(body, "1  previous") {
		t.Fatalf("base displaced head under tight budget: %.160s", body)
	}
	warm := slimSurveyHistory(CommonPrompts{}, "task", survey, 256000, true)
	if len(warm) != 4 || !reflect.DeepEqual(warm[:3], survey.Messages[:3]) || warm[3].Parts[0].Text != summary {
		t.Fatalf("cached mixed batch was not reused exactly once (%d messages)", len(warm))
	}
}

func TestHandoffCitationRequiresAnIndependentFilename(t *testing.T) {
	for _, tc := range []struct {
		summary, path string
		want          bool
	}{
		{"api/types.go:23", "other/types.go", false},
		{"see \u0060types.go\u0060", "other/types.go", true},
		{"compare ./types.go.", "types.go", true},
		{"api/types.go and types.go:8", "other/types.go", true},
		{"extra_types.go:42", "types.go", false},
		{"types.go.orig", "types.go", false},
		{"pkg/a.go", "pkg/a.go", true},
		{"pkg/a.go.old", "pkg/a.go", false},
		{"otherpkg/a.go:1", "pkg/a.go", false},
		{"nested/pkg/a.go:1", "pkg/a.go", false},
		{"nested/pkg/a.go:1 and ./pkg/a.go:2", "pkg/a.go", true},
		{"called from pkg/a.go.", "pkg/a.go", true},
	} {
		if got := readPathCited(tc.summary, tc.path); got != tc.want {
			t.Errorf("citation %q for %q = %v", tc.summary, tc.path, got)
		}
	}
}

func TestShouldSlimSurveyHistoryGating(t *testing.T) {
	opts := Options{Model: "home-model", EndpointModel: "home"}
	homeEp := Endpoint{Name: "home", ContextWindow: 256_000}
	spareEp := Endpoint{Name: "spare", ContextWindow: 256_000}

	smallSurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "L1"}, {Kind: llm.PartText, Text: "L2", Cache: true}, {Kind: llm.PartText, Text: "task"}}},
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey summary"}}},
		},
	}

	// Warm home cache + small survey -> keep full transcript (do not slim).
	if shouldSlimSurveyHistory(opts, smallSurvey, homeEp, 2, true) {
		t.Fatal("warm home cache with small survey should not slim")
	}
	// Overflow endpoint -> always slim (cold cache).
	if !shouldSlimSurveyHistory(opts, smallSurvey, spareEp, 2, true) {
		t.Fatal("overflow endpoint should always slim")
	}
	// Cold planner cache on home -> slim.
	if !shouldSlimSurveyHistory(opts, smallSurvey, homeEp, 2, false) {
		t.Fatal("cold planner cache on home should slim")
	}

	// Large fanout payoff (e.g. 50k survey * 6 workers = 300k > 250k) -> slim even when warm.
	medSurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("a", 200_000)}}}, // ~50k tokens
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey summary"}}},
		},
	}
	if !shouldSlimSurveyHistory(opts, medSurvey, homeEp, 6, true) {
		t.Fatal("high survey*workerCount fanout should trigger slimming")
	}
	if shouldSlimSurveyHistory(opts, medSurvey, homeEp, 2, true) {
		t.Fatal("moderate survey with 2 workers should stay unslimmed when cache is warm")
	}

	// Large-window models (>300k, e.g. 1M) scale the fanout ceiling proportionally
	// with handoffSurveyTokenCap so moderate multi-worker fanout does not slim prematurely.
	largeEp := Endpoint{Name: "home", ContextWindow: 1_048_576}
	if shouldSlimSurveyHistory(opts, medSurvey, largeEp, 6, true) {
		t.Fatal("1M window should scale fanout ceiling and keep 50k*6 survey unslimmed when warm")
	}
	bigSurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: strings.Repeat("a", 800_000)}}}, // ~200k tokens
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey summary"}}},
		},
	}
	if shouldSlimSurveyHistory(opts, bigSurvey, largeEp, 5, true) {
		t.Fatal("1M window should keep 200k*5 (~1M <= 1.11M) survey unslimmed when warm")
	}
	if !shouldSlimSurveyHistory(opts, bigSurvey, largeEp, 7, true) {
		t.Fatal("1M window should still slim when aggregate fanout exceeds scaled ceiling")
	}
}

func TestMeasuredSurveyFanoutRequiresMeasuredSavingsAndKeepsWindowLimits(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: strings.Repeat("a", 184_000)}
	survey := agent.Result{Text: strings.Repeat("facts ", 1_000)}
	survey.Messages = []llm.Message{
		{Role: "user", Parts: surveyInitialParts(common, "task")},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "c", Name: "grep", Args: json.RawMessage(`{"pattern":"test"}`)}},
		}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "c", Content: "a.go:10: test"}}}},
		llm.TextMessage("assistant", survey.Text),
	}
	measured := llm.Usage{CacheRead: 52_000, UncachedInput: 3_000}
	homeOpts := Options{Model: "test-model", Client: &llm.Client{Provider: llm.Provider{Name: "provider"}}}
	surveyCache := homeOpts.surveyCache
	oneTurn := agent.Stats{Turns: 1}
	if (Options{}).surveyCache(true, agent.Stats{Turns: 1, StreamDrops: 1}, measured) != (plannerCache{warm: true}) {
		t.Fatal("stream drops should prevent verified input measurement")
	}
	warm := surveyCache(true, oneTurn, measured)
	for _, tc := range []struct {
		name, provider string
		window         int
		cache          plannerCache
		wantFull       bool
	}{
		{"hot", "provider", 272_000, warm, true},
		{"other provider warm measured", "other", 272_000, warm, true},
		{"no fresh usage", "provider", 272_000, plannerCache{warm: true}, false},
		{"expired", "provider", 272_000, surveyCache(false, oneTurn, measured), false},
		{"multiple planner turns warm", "provider", 272_000, surveyCache(true, agent.Stats{Turns: 2}, llm.Usage{CacheRead: 104_000, UncachedInput: 6_000}), true},
		{"multiple planner turns oversized per-turn prompt", "provider", 272_000, surveyCache(true, agent.Stats{Turns: 2}, llm.Usage{CacheRead: 190_000}), false},
		{"different effort on retry", "provider", 272_000, surveyCache(true, agent.Stats{Turns: 1, StreamDrops: 1}, measured), false},
		{"moderate reuse (small diff task >20%)", "provider", 272_000, surveyCache(true, oneTurn, llm.Usage{CacheRead: 32_000, UncachedInput: 23_000}), true},
		{"low reuse", "provider", 272_000, surveyCache(true, oneTurn, llm.Usage{CacheRead: 20_000, UncachedInput: 35_000}), false},
		{"context compacted planner", "provider", 272_000, surveyCache(true, agent.Stats{Turns: 2, StopReason: agent.StopReasonContextWindow}, measured), false},
		{"reported prompt too large", "provider", 272_000, surveyCache(true, oneTurn, llm.Usage{CacheRead: 95_000}), false},
		{"window too small", "provider", 100_000, warm, false},
		{"reported input exceeds share", "provider", 120_000, warm, false},
		{"1M window retains 250k survey", "provider", 1_048_576, surveyCache(true, oneTurn, llm.Usage{CacheRead: 245_000, UncachedInput: 5_000}), true},
		{"1M window slims >400k survey", "provider", 1_048_576, surveyCache(true, oneTurn, llm.Usage{CacheRead: 405_000, UncachedInput: 5_000}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Model: "test-model", EndpointModel: "provider/test-model", ContextWindow: tc.window,
				surveyTaskText: "task", Client: &llm.Client{Provider: llm.Provider{Name: tc.provider}}}
			history, full := directionHistory(opts, common, survey, 7, tc.cache)
			home := history(opts.homeEndpoint())
			overflow := history(Endpoint{Name: "spare", ContextWindow: tc.window})
			if full != tc.wantFull || (&home[0] == &survey.Messages[0]) != tc.wantFull || len(overflow) != 2 {
				t.Fatalf("full=%v home=%d overflow=%d", full, len(home), len(overflow))
			}
			if !reflect.DeepEqual(home[0], survey.Messages[0]) || !reflect.DeepEqual(overflow[0], survey.Messages[0]) {
				t.Fatal("changed the common prompt")
			}
		})
	}
	t.Run("resume without replaying worker turns", func(t *testing.T) {
		opts := Options{Model: "test-model", ContextWindow: 272_000, surveyTaskText: "task",
			Client: &llm.Client{Provider: llm.Provider{Name: "provider"}}}
		cps := NewCheckpointStore(t.TempDir())
		key := strings.Repeat("e", 64)
		cp := newCheckpointCoordinator(cps, key, opts.Model, false)
		cp.recordSurveyDone(survey, AgentReport{Name: "survey"}, "task")
		cp.recordDirectionsDone([]Direction{{Name: "checks"}}, nil, AgentReport{Name: "planner"}, warm, true)
		base := len(survey.Messages)
		progress := agent.TurnCheckpoint{Model: opts.Model, BaseHistoryLen: base, CompletedTurns: 1}
		progress.Messages = append(append([]llm.Message(nil), survey.Messages...), llm.TextMessage("user", "review"), survey.Messages[1], survey.Messages[2])
		_, save := cp.agentHooks("reviewer-d1", agent.RunConfig{CheckpointModel: opts.Model, History: survey.Messages})
		save(progress)
		retry := newCheckpointCoordinator(cps, key, opts.Model, false)
		plan := retry.directionsState()
		restored, _, ok := retry.surveyState(common, opts, nil)
		if !ok || plan == nil || !plan.cache.warm || plan.cache.verifiedInput != warm.verifiedInput || plan.cache.restoredFull == nil || !*plan.cache.restoredFull {
			t.Fatal("lost measured handoff on restart")
		}
		history, full := directionHistory(opts, common, restored, 7, plan.cache)
		resume, _ := retry.agentHooks("reviewer-d1", agent.RunConfig{CheckpointModel: opts.Model, History: history(opts.homeEndpoint())})
		if !full || resume == nil || resume.CompletedTurns != 1 {
			t.Fatal("restored plan invalidated a completed tool turn")
		}
		// An estimate beyond the original threshold must not flip the
		// layout after serialization. A smaller actual window still wins.
		restored.Messages[1].Parts[0].ToolUse.Args = json.RawMessage(`{"escaped":"` + strings.Repeat("\\u003e", 2_000) + `"}`)
		if _, full := directionHistory(opts, common, restored, 7, plan.cache); !full {
			t.Fatal("recomputed layout from serialized argument length")
		}
		// The measured planner prompt fits, but the current transcript
		// estimate is over 45% of the smaller window.
		opts.ContextWindow = 128_000
		restored.Messages[1].Parts[0].ToolUse.Args = json.RawMessage(`{"escaped":"` + strings.Repeat("\\u003e", 8_000) + `"}`)
		if _, full := directionHistory(opts, common, restored, 7, plan.cache); full {
			t.Fatal("restored layout bypassed current per-worker transcript limit")
		}
		restored.Messages[1].Parts[0].ToolUse.Args = json.RawMessage(`{}`)
		opts.ContextWindow = 96_000
		if _, full := directionHistory(opts, common, restored, 7, plan.cache); full {
			t.Fatal("restored history exceeded the new window share")
		}
		other := newCheckpointCoordinator(cps, key, "other", false)
		if saved := other.directionsState(); saved == nil || saved.cache.warm {
			t.Fatal("reused the original endpoint's cache on failover")
		}
		other.recordDirectionsDone([]Direction{{Name: "fallback"}}, nil, AgentReport{Name: "planner"}, warm, true)
		back := newCheckpointCoordinator(cps, key, opts.Model, false)
		if saved := back.directionsState(); saved == nil || saved.cache.warm || saved.cache.verifiedInput != 0 {
			t.Fatal("applied the backup planner's measurement to the original endpoint")
		}
	})
}

func TestResumeRefreshesEqualLengthSurveyPrefix(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: "diff"}
	raw := []llm.Message{
		{Role: "user", Parts: surveyInitialParts(common, "task")},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "old reasoning"}},
			{Kind: llm.PartText, Text: "facts", Cache: true},
		}},
	}
	short := slimSurveyHistory(common, "task", agent.Result{Messages: raw, Text: "facts"}, 128_000, true)
	for _, name := range []string{"planner", "reviewer-d1", "recheck"} {
		cp := newCheckpointCoordinator(NewCheckpointStore(t.TempDir()), strings.Repeat("a", 64), "home", false)
		_, save := cp.agentHooks(name, agent.RunConfig{CheckpointModel: "home", History: raw})
		msgs := append(append([]llm.Message(nil), raw...), llm.TextMessage("user", "worker task"), llm.TextMessage("assistant", "answer"))
		msgs[3].Parts[0].Cache = true
		save(agent.TurnCheckpoint{Model: "home", BaseHistoryLen: len(raw), CompletedTurns: 1, Messages: msgs, CacheMarks: agent.ExtractCacheMarks(msgs)})
		resume, _ := cp.agentHooks(name, agent.RunConfig{CheckpointModel: "home", History: short})
		if resume == nil || len(short) != len(raw) || !reflect.DeepEqual(resume.Messages[:2], short) ||
			!reflect.DeepEqual(resume.Messages[2:], msgs[2:]) || !reflect.DeepEqual(resume.CacheMarks, agent.ExtractCacheMarks(resume.Messages)) {
			t.Fatalf("invalid %s history after window change: %+v", name, resume)
		}
		again, _ := cp.agentHooks(name, agent.RunConfig{CheckpointModel: "home", History: raw})
		if again == nil || !reflect.DeepEqual(again.Messages, msgs) {
			t.Fatal("changed the stored worker history")
		}
	}
}

func TestWarmSurveyDoesNotRetainLargeUncitedOutput(t *testing.T) {
	for _, tc := range []struct {
		summary, overhead int
		want              bool
	}{
		{1_000, 100, true},
		{2_000, 10_000, true},
		{4_000, 15_000, true},
		{2_000, 20_000, false},
		{20_000, 25_000, false},
		{50_000, 35_000, false},
	} {
		prefix := llm.TextMessage("user", strings.Repeat("d", 150_000))
		history := func(n int) []llm.Message {
			return []llm.Message{prefix, llm.TextMessage("assistant", strings.Repeat("x", 4*n))}
		}
		if got := worthKeepingSurvey(history(tc.summary+tc.overhead), history(tc.summary)); got != tc.want {
			t.Errorf("summary=%d overhead=%d kept=%v want=%v", tc.summary, tc.overhead, got, tc.want)
		}
	}
	// Cached reasoning tokens in raw Survey turns must not count as removable waste.
	prefix := llm.TextMessage("user", strings.Repeat("d", 150_000))
	rawWithReasoning := []llm.Message{
		prefix,
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: strings.Repeat("think ", 20_000)}},
			{Kind: llm.PartText, Text: strings.Repeat("x", 4*10_000)},
		}},
	}
	compact := []llm.Message{prefix, llm.TextMessage("assistant", strings.Repeat("x", 4*10_000))}
	if !worthKeepingSurvey(rawWithReasoning, compact) {
		t.Fatal("cached PartReasoning tokens should not disqualify keeping warm survey verbatim")
	}
}

func TestCachedSurveyPrefixIgnoresReasoningOverhead(t *testing.T) {
	common := CommonPrompts{Repository: "repo", Change: "diff"}
	survey := agent.Result{
		Text: "Check a.go:1.",
		Messages: []llm.Message{
			{Role: "user", Parts: surveyInitialParts(common, "task")},
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: strings.Repeat("thought ", 4_000)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "r1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "r1", Content: "a.go (lines 1-1 of 1)\n    1  func A() {}\n"}},
			}},
			llm.TextMessage("assistant", "Check a.go:1."),
		},
	}
	warm := slimSurveyHistory(common, "task", survey, 256_000, true)
	if len(warm) != 4 || !reflect.DeepEqual(warm[:3], survey.Messages[:3]) {
		t.Fatalf("expected warm slimming to salvage cited turn despite large reasoning, got %d messages", len(warm))
	}
}

func TestIsPlannerCacheWarm(t *testing.T) {
	if !isPlannerCacheWarm(llm.Usage{}, 5*time.Second, false) {
		t.Fatal("zero usage fast planner should default to warm")
	}
	if !isPlannerCacheWarm(llm.Usage{UncachedInput: 100, CacheRead: 900}, 5*time.Second, false) {
		t.Fatal("90% hit rate should be warm")
	}
	if isPlannerCacheWarm(llm.Usage{UncachedInput: 800, CacheRead: 200}, 5*time.Second, false) {
		t.Fatal("20% hit rate should be cold")
	}
	if !isPlannerCacheWarm(llm.Usage{UncachedInput: 100, CacheRead: 900}, 2*time.Minute, false) {
		t.Fatal("90% measured hit rate within 3m active duration should remain warm")
	}
	if isPlannerCacheWarm(llm.Usage{UncachedInput: 400, CacheRead: 600}, 2*time.Minute, false) {
		t.Fatal("60% hit rate >90s should be treated as cold")
	}
	if isPlannerCacheWarm(llm.Usage{UncachedInput: 100, CacheRead: 900}, 4*time.Minute, false) {
		t.Fatal("slow planner (>3m) should be treated as cold")
	}
	if isPlannerCacheWarm(llm.Usage{}, 5*time.Second, true) {
		t.Fatal("planner fallback should be treated as cold")
	}
}

func TestDirectionHistorySharedPerReviewAndWindow(t *testing.T) {
	opts := Options{Model: "home", ContextWindow: 256_000, surveyTaskText: "task"}
	survey := agent.Result{
		Text: "facts",
		Messages: []llm.Message{
			llm.TextMessage("user", "shared prefix"),
			llm.TextMessage("assistant", "raw history"),
		},
	}
	historyFor, verbatim := directionHistory(opts, CommonPrompts{}, survey, 4, plannerCache{warm: true})
	if !verbatim || &historyFor(opts.homeEndpoint())[0] != &survey.Messages[0] {
		t.Fatal("worker lost the warm prefix")
	}
	results := make([][]llm.Message, 12)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i] = historyFor(Endpoint{Name: "other", ContextWindow: 128_000})
		})
	}
	wg.Wait()
	for _, history := range results {
		if len(history) != 2 || history[1].Parts[0].Text != "facts" || &history[0] != &results[0][0] {
			t.Fatalf("overflow history was rebuilt or unsanitized: %+v", history)
		}
	}
	other := historyFor(Endpoint{Name: "small", ContextWindow: 32_000})
	if &other[0] == &results[0][0] {
		t.Fatal("different windows must have independent budgets")
	}
	cold, verbatim := directionHistory(opts, CommonPrompts{}, survey, 4, plannerCache{})
	if verbatim || &cold(opts.homeEndpoint())[0] == &survey.Messages[0] {
		t.Fatal("cold endpoint used raw history")
	}
}

func TestSlimSurveyHistoryPreservesL0L2StripsNoiseAndKeepsCitedReads(t *testing.T) {
	common := CommonPrompts{
		System:     "L0 system",
		Repository: "L1 repo rules",
		Change:     "L2 numbered diff",
	}
	initial := surveyInitialParts(common, "survey task")
	narrowOut := "internal/auth/token.go (lines 1-2 of 3)\n    1  package auth\n    2  func Narrow() {}\n"
	wideOut := "internal/auth/token.go (lines 1-3 of 3)\n    1  package auth\n    2  func Narrow() {}\n    3  func CheckToken() error { return nil }\n"
	uncitedOut := "internal/util/unused.go (lines 1-2 of 2)\n    1  package util\n    2  func UnusedHelper() {}\n"

	survey := agent.Result{
		Text: "Key finding area: internal/auth/token.go CheckToken handles auth validation.",
		Messages: []llm.Message{
			{Role: "user", Parts: initial},
			// Turn 1: reasoning + narrow read + 0-match grep + errored call
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "SECRET_REASONING_THOUGHT"}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "read_file", Args: json.RawMessage(`{"path":"internal/auth/token.go","start_line":1,"end_line":2}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t2", Name: "grep", Args: json.RawMessage(`{"pattern":"NO_MATCH_TOKEN"}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t3", Name: "read_file", Args: json.RawMessage(`{"path":"missing.go"}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t1", Content: narrowOut}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t2", Content: "no matches found"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t3", Content: "ERROR_MISSING_FILE", IsError: true}},
			}},
			// Turn 2: wider read superseding t1 + uncited read
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t4", Name: "read_file", Args: json.RawMessage(`{"path":"internal/auth/token.go","start_line":1,"end_line":3}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t5", Name: "read_file", Args: json.RawMessage(`{"path":"internal/util/unused.go","start_line":1,"end_line":2}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t4", Content: wideOut}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t5", Content: uncitedOut}},
			}},
			// Final assistant survey summary
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: "FINAL_REASONING"}},
				{Kind: llm.PartText, Text: "Key finding area: internal/auth/token.go CheckToken handles auth validation."},
			}},
		},
	}

	slim := slimSurveyHistory(common, "survey task", survey, 256_000, false)
	if len(slim) != 2 {
		t.Fatalf("expected 2-message slimmed history, got %d", len(slim))
	}
	// Message 0 must be byte-identical to original L1 + L2 + surveyTask.
	if slim[0].Role != "user" || len(slim[0].Parts) != 3 {
		t.Fatalf("unexpected msg 0: %+v", slim[0])
	}
	for i := 0; i < 3; i++ {
		if slim[0].Parts[i].Text != initial[i].Text || slim[0].Parts[i].Cache != initial[i].Cache {
			t.Fatalf("msg0 part %d drifted: got %+v want %+v", i, slim[0].Parts[i], initial[i])
		}
	}
	// Message 1 must be assistant, Cache=true, zero reasoning/tool_use/tool_result parts.
	if slim[1].Role != "assistant" || len(slim[1].Parts) != 1 || !slim[1].Parts[0].Cache {
		t.Fatalf("unexpected msg 1: %+v", slim[1])
	}
	body := slim[1].Parts[0].Text
	if !strings.Contains(body, "CheckToken handles auth validation") {
		t.Fatalf("missing survey summary in slimmed handoff:\n%s", body)
	}
	if !strings.Contains(body, "func CheckToken() error") {
		t.Fatalf("missing cited wider read in slimmed handoff:\n%s", body)
	}
	if strings.Count(body, "func Narrow()") != 1 {
		t.Fatalf("superseded narrow read was not deduplicated:\n%s", body)
	}
	for _, forbidden := range []string{"SECRET_REASONING_THOUGHT", "FINAL_REASONING", "NO_MATCH_TOKEN", "ERROR_MISSING_FILE", "UnusedHelper"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("slimmed handoff leaked stripped content %q:\n%s", forbidden, body)
		}
	}
}
