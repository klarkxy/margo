package review

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestSoftOutputTokenBudgetForScaling(t *testing.T) {
	if got := SoftOutputTokenBudgetFor(nil, ""); got != 0 {
		t.Fatalf("nil input budget = %d, want 0", got)
	}
	if got := SoftOutputTokenBudgetFor(&source.ReviewInput{}, ""); got != 0 {
		t.Fatalf("nil diff budget = %d, want 0", got)
	}
	small := makeDiffInput(t, 1, 20)
	med := makeDiffInput(t, 5, 40)
	large := makeDiffInput(t, 12, 50)
	xlarge := makeDiffInput(t, 30, 50)

	if got := SoftOutputTokenBudgetFor(small, ""); got != 24_000 {
		t.Fatalf("small default budget = %d, want 24000", got)
	}
	if got := SoftOutputTokenBudgetFor(med, ""); got != 48_000 {
		t.Fatalf("medium default budget = %d, want 48000", got)
	}
	if got := SoftOutputTokenBudgetFor(large, ""); got != 80_000 {
		t.Fatalf("large default budget = %d, want 80000", got)
	}
	if got := SoftOutputTokenBudgetFor(xlarge, ""); got != 120_000 {
		t.Fatalf("xlarge default budget = %d, want 120000", got)
	}
	if got := SoftOutputTokenBudgetFor(xlarge, store.IntensityHeavy); got != 220_000 {
		t.Fatalf("xlarge heavy budget = %d, want 220000", got)
	}
}

func TestConservativeFilterDeterministicShortCircuit(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	common := BuildCommon(input, "en")

	t.Run("skips LLM when all findings are protected, diff-touching, and repo-grounded", func(t *testing.T) {
		var calls atomic.Int32
		client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			calls.Add(1)
			return terminalEvents("", `{"analysis":[],"comment_ids":[]}`), nil
		}}
		findings := []finding.Finding{
			{
				ID: "f-race", Kind: finding.KindBug, Severity: finding.SeverityError,
				Path: "x.go", StartLine: 1, EndLine: 1,
				Title:    "Data race on shared map",
				Scenario: "Concurrent map read and write causes crash.",
				Evidence: []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "line 1"}},
			},
			{
				ID: "f-leak", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning,
				Path: "x.go", StartLine: 1, EndLine: 1,
				Title:    "Possible goroutine leak",
				Scenario: "Worker goroutine may never exit on cancellation.",
				Evidence: []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "line 1"}},
			},
		}
		ev := VerifyFindingsEvidence(t.Context(), findings, input)
		opts := Options{
			Input:       input,
			Client:      client,
			Model:       "fake",
			Pool:        NewWorkerPool(1),
			Experiments: Experiments{ConservativeFilter: true},
		}
		kept, rep, agentRep, err := runConservativeFilter(t.Context(), opts, common, nil, findings, &ev, nil, stageReviewer, nil, func(string, llm.Usage) {})
		if err != nil {
			t.Fatalf("runConservativeFilter: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 LLM calls on deterministic short-circuit, got %d", calls.Load())
		}
		if !rep.Enabled || !rep.ShortCircuited || rep.EvaluatedCount != 2 || rep.KeptCount != 2 || agentRep != nil {
			t.Fatalf("unexpected report: rep=%+v agentRep=%+v", rep, agentRep)
		}
		if len(kept) != 2 {
			t.Fatalf("expected 2 findings kept, got %d", len(kept))
		}
	})

	t.Run("invokes LLM when protected finding has external speculation or untouched line", func(t *testing.T) {
		protectedExternal := finding.Finding{
			ID: "f-ext", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "x.go", StartLine: 1, EndLine: 1,
			Title:    "Data race inside unverified third-party library",
			Scenario: "Assumes external dependency internals are not thread-safe.",
			Evidence: []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "line 1"}},
		}
		if canShortCircuitConservativeFilter([]finding.Finding{protectedExternal}, input, nil) {
			t.Fatal("protected finding with external speculation signal must not short-circuit")
		}
		protectedUntouched := finding.Finding{
			ID: "f-old", Kind: finding.KindBug, Severity: finding.SeverityWarning,
			Path: "other.go", StartLine: 50, EndLine: 55,
			Title:    "Memory leak in untouched helper",
			Scenario: "Pre-existing resource leak outside the diff.",
		}
		if canShortCircuitConservativeFilter([]finding.Finding{protectedUntouched}, input, nil) {
			t.Fatal("protected bug on untouched line must not short-circuit")
		}
		protectedUnverified := finding.Finding{
			ID: "f-unv", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "x.go", StartLine: 1, EndLine: 1,
			Title:    "Data race on map",
			Scenario: "Concurrent access.",
		}
		unverifiedEv := &EvidenceVerificationReport{
			UnverifiedRefs: 1,
			Findings:       []FindingEvidenceCheck{{FindingID: "f-unv", UnverifiedRefs: 1}},
		}
		if canShortCircuitConservativeFilter([]finding.Finding{protectedUnverified}, input, unverifiedEv) {
			t.Fatal("protected finding with unverified refs must not short-circuit")
		}
	})
}

func TestShouldSlimSurveyHistoryIgnoresPartReasoning(t *testing.T) {
	opts := Options{Model: "home-model", EndpointModel: "home"}
	homeEp := Endpoint{Name: "home", ContextWindow: 256_000}

	// Non-reasoning tokens are tiny (~1k), while PartReasoning is huge (~120k > 90k cap).
	// Warm home endpoint must NOT trigger premature slimming because of PartReasoning.
	reasoningHeavySurvey := agent.Result{
		Text: "survey summary",
		Messages: []llm.Message{
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartText, Text: "L1"},
				{Kind: llm.PartText, Text: "L2", Cache: true},
				{Kind: llm.PartText, Text: "task"},
			}},
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Text: strings.Repeat("thinking ", 60_000)}},
				{Kind: llm.PartText, Text: "survey summary"},
			}},
		},
	}
	if shouldSlimSurveyHistory(opts, reasoningHeavySurvey, homeEp, 4, true) {
		t.Fatal("shouldSlimSurveyHistory must exclude PartReasoning so warm KV prefix stays intact")
	}
}

type protoTestStreamer struct {
	sequenceStreamer
	protocol string
}

func (s *protoTestStreamer) WireProtocol() string { return s.protocol }

func TestStripOpenAIChatSurveyReasoning(t *testing.T) {
	common := CommonPrompts{Repository: "L1-repo", Change: "L2-diff"}
	msgs := []llm.Message{
		{Role: "user", Parts: surveyInitialParts(common, "survey-task")},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, Text: "huge survey thought"}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "t1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
		}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "t1", Content: "ok"}}}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, Text: "final thought"}},
			{Kind: llm.PartText, Text: "Survey summary."},
		}},
	}

	chatClient := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat}}
	stripped := stripOpenAIChatSurveyReasoning(chatClient, msgs)
	if len(stripped) != len(msgs) {
		t.Fatalf("len = %d, want %d", len(stripped), len(msgs))
	}
	// Message 0 (L1/L2/task) must remain byte-identical.
	if !messagesEqual(stripped[:1], msgs[:1]) {
		t.Fatal("L1/L2 message 0 was modified")
	}
	for i, msg := range stripped[1:] {
		for _, p := range msg.Parts {
			if p.Kind == llm.PartReasoning {
				t.Fatalf("message %d still contains PartReasoning after openai-chat handoff strip", i+1)
			}
		}
	}
	// Original slice must not be mutated.
	if msgs[1].Parts[0].Kind != llm.PartReasoning {
		t.Fatal("stripOpenAIChatSurveyReasoning mutated input slice")
	}

	// Empty protocol defaults to openai-chat and must also strip reasoning.
	defaultChatClient := &llm.Client{Provider: llm.Provider{Name: "default-chat"}}
	if got := stripOpenAIChatSurveyReasoning(defaultChatClient, msgs); got[1].Parts[0].Kind == llm.PartReasoning {
		t.Fatal("empty protocol (default openai-chat) should strip PartReasoning")
	}

	// Anthropic and OpenAI Responses must keep reasoning blocks intact.
	for _, proto := range []string{llm.ProtocolAnthropic, llm.ProtocolOpenAIResponses} {
		client := &llm.Client{Provider: llm.Provider{Protocol: proto}}
		kept := stripOpenAIChatSurveyReasoning(client, msgs)
		if kept[1].Parts[0].Kind != llm.PartReasoning {
			t.Fatalf("protocol %q should not strip PartReasoning", proto)
		}
	}

	// End-to-end Run check with openai-chat WireProtocol: Planner & Reviewer must
	// not receive Survey's PartReasoning while L0/L1/L2 remain identical.
	st := &protoTestStreamer{protocol: llm.ProtocolOpenAIChat}
	st.responses = [][]llm.Event{
		{
			{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolOpenAIChat, TextDelta: "survey-internal-reasoning", Complete: true}},
			{Kind: llm.EventTextDelta, Text: "1. Purpose\nTest.\n2. Facts\nx.go:1.\n3. Open questions\nNone."},
			{Kind: llm.EventDone, StopReason: "stop"},
		},
		terminalEvents("", directionsJSON(1)),
		terminalEvents("", `{"findings":[]}`),
	}
	_, err := Run(t.Context(), Options{
		Input:  makeDiffInput(t, 1, 20),
		Client: st,
		Model:  "gateway/model",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(st.requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(st.requests))
	}
	for stageIdx, req := range st.requests[1:] {
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if p.Kind == llm.PartReasoning {
					t.Fatalf("stage %d received Survey PartReasoning over openai-chat", stageIdx+1)
				}
			}
		}
	}
}

func TestWarmPlannerBypassesLaunchGateWithOverflow(t *testing.T) {
	st := &warmPlannerStreamer{started: make(chan struct{}, 2), release: make(chan struct{})}
	overflowClient := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"findings":[]}`)}}
	input := surveyTestInput(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{
			Input:       input,
			Client:      st,
			Model:       "home",
			Plan:        "survey",
			Concurrency: 2,
			Overflow:    []Endpoint{{Name: "overflow", Client: overflowClient, Model: "overflow"}},
		})
		done <- err
	}()
	// Both home reviewers must start concurrently without waiting on launchGate
	// even though an Overflow endpoint is configured.
	for range 2 {
		select {
		case <-st.started:
		case err := <-done:
			t.Fatalf("review finished before both home workers started: %v", err)
		case <-ctx.Done():
			close(st.release)
			if runErr := <-done; runErr != nil {
				t.Logf("run exited with %v", runErr)
			}
			t.Fatal("home reviewers serialized behind launchGate despite warm Planner when Overflow was configured")
		}
	}
	close(st.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAsyncCoalescedCheckpointWriterAndFlush(t *testing.T) {
	dir := t.TempDir()
	cpStore := NewCheckpointStore(dir)
	key := strings.Repeat("b", 64)
	cp := newCheckpointCoordinator(cpStore, key, "home", false)
	cp.startAsyncWriter()

	history := []llm.Message{llm.TextMessage("user", "prefix"), llm.TextMessage("assistant", "summary")}
	cp.recordSurveyDone(agent.Result{Text: "summary", Messages: history}, AgentReport{Name: "survey"}, "task")

	// Rapid burst of mid-turn saves across concurrent workers must coalesce cleanly
	// without blocking or losing the final turn after closeAsyncWriter().
	var wg sync.WaitGroup
	for w := 1; w <= 4; w++ {
		name := fmt.Sprintf("reviewer-d%d", w)
		wg.Go(func() {
			for turn := 1; turn <= 10; turn++ {
				msgs := append(append([]llm.Message(nil), history...), llm.TextMessage("user", fmt.Sprintf("turn-%d", turn)))
				cp.saveTurn(name, agent.TurnCheckpoint{
					Model:          "home",
					BaseHistoryLen: len(history),
					CompletedTurns: turn,
					Messages:       msgs,
				})
			}
		})
	}
	wg.Wait()
	cp.closeAsyncWriter()

	loaded, err := cpStore.Load(key)
	if err != nil || loaded == nil {
		t.Fatalf("Load after closeAsyncWriter: loaded=%v err=%v", loaded, err)
	}
	for w := 1; w <= 4; w++ {
		name := fmt.Sprintf("reviewer-d%d", w)
		got, ok := loaded.InProgressAgents[name]
		if !ok || got.CompletedTurns != 10 {
			t.Fatalf("%s persisted turn = %d (ok=%v), want 10", name, got.CompletedTurns, ok)
		}
	}
}

func TestMessagesEqualChecksAllPartFields(t *testing.T) {
	base := func() []llm.Message {
		return []llm.Message{{
			Role: "assistant",
			Parts: []llm.Part{{
				Kind:        llm.PartText,
				Index:       1,
				HasIndex:    true,
				Text:        "hello",
				Phase:       "commentary",
				PhaseModel:  "gpt-5",
				PhaseProto:  llm.ProtocolOpenAIResponses,
				Cache:       true,
				AttemptOnly: false,
				ToolUse:     &llm.ToolUse{Index: 2, ID: "t1", Name: "grep", Args: json.RawMessage(`{"pattern":"a"}`)},
				ToolResult:  &llm.ToolResult{ToolUseID: "t1", Content: "hit", IsError: false},
				Reasoning:   &llm.ReasoningBlock{Index: 3, Protocol: llm.ProtocolAnthropic, Model: "m1", Text: "think", Signature: "sig"},
			}},
		}}
	}
	if !messagesEqual(base(), base()) {
		t.Fatal("identical messages must compare equal")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*llm.Part)
	}{
		{"Index", func(p *llm.Part) { p.Index = 9 }},
		{"HasIndex", func(p *llm.Part) { p.HasIndex = false }},
		{"Phase", func(p *llm.Part) { p.Phase = "final_answer" }},
		{"PhaseModel", func(p *llm.Part) { p.PhaseModel = "other-model" }},
		{"PhaseProto", func(p *llm.Part) { p.PhaseProto = llm.ProtocolOpenAIChat }},
		{"AttemptOnly", func(p *llm.Part) { p.AttemptOnly = true }},
		{"Cache", func(p *llm.Part) { p.Cache = false }},
		{"ToolUse.Index", func(p *llm.Part) { p.ToolUse.Index = 7 }},
		{"Reasoning.Model", func(p *llm.Part) { p.Reasoning.Model = "m2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := base()
			tc.mutate(&other[0].Parts[0])
			if messagesEqual(base(), other) {
				t.Fatalf("messagesEqual ignored difference in %s", tc.name)
			}
		})
	}
}

func BenchmarkAsyncCheckpointPersist(b *testing.B) {
	baseCP := checkpointWithWorkers(6, 64<<10)
	b.Run("sync_saveTurn", func(b *testing.B) {
		cpStore := NewCheckpointStore(b.TempDir())
		cp := newCheckpointCoordinator(cpStore, baseCP.Key, "home", false)
		cp.cp = baseCP
		turn := baseCP.InProgressAgents["reviewer-d1"]
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			turn.CompletedTurns = i + 1
			cp.saveTurn("reviewer-d1", turn)
		}
	})
	b.Run("async_coalesced_saveTurn", func(b *testing.B) {
		cpStore := NewCheckpointStore(b.TempDir())
		cp := newCheckpointCoordinator(cpStore, baseCP.Key, "home", false)
		cp.cp = baseCP
		cp.startAsyncWriter()
		defer cp.closeAsyncWriter()
		turn := baseCP.InProgressAgents["reviewer-d1"]
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			turn.CompletedTurns = i + 1
			cp.saveTurn("reviewer-d1", turn)
		}
		b.StopTimer()
		cp.flush()
	})
}

func BenchmarkCaptureToolArgsAndMessagesEqual(b *testing.B) {
	msgs := make([]llm.Message, 0, 21)
	msgs = append(msgs, llm.TextMessage("user", strings.Repeat("diff ", 8000)))
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			llm.Message{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{
					ID:   fmt.Sprintf("call-%d", i),
					Name: "read_file",
					Args: json.RawMessage(fmt.Sprintf(`{"path":"internal/pkg/file_%d.go","start_line":1,"end_line":120}`, i)),
				}},
			}},
			llm.Message{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{
					ToolUseID: fmt.Sprintf("call-%d", i),
					Content:   strings.Repeat("code line\n", 100),
				}},
			}},
		)
	}
	cloned := agent.CloneMessagesWithCacheMarks(msgs, nil)

	b.Run("captureToolArgs_compactASCII", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := captureToolArgs(msgs); len(got) != 0 {
				b.Fatalf("unexpected captured args: %d", len(got))
			}
		}
	})
	b.Run("messagesEqual_cloned", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !messagesEqual(msgs, cloned) {
				b.Fatal("expected equal")
			}
		}
	})
}

func BenchmarkConservativeFilterShortCircuit(b *testing.B) {
	input := testInput()
	findings := []finding.Finding{
		{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "Data race on map", Scenario: "Concurrent map access."},
		{ID: "f2", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "Memory leak on error path", Scenario: "Handle is never closed."},
		{ID: "f3", Kind: finding.KindInvestigate, Path: "x.go", StartLine: 1, EndLine: 1, Title: "Backward compatibility break", Scenario: "Wire schema changed."},
	}
	ev := &EvidenceVerificationReport{TotalFindings: 3, TotalRefs: 3, VerifiedRefs: 3}
	b.ReportAllocs()
	for b.Loop() {
		if !canShortCircuitConservativeFilter(findings, input, ev) {
			b.Fatal("expected short-circuit")
		}
	}
}

// Keep unused iter import guard clean if warmPlannerStreamer is used.
var _ iter.Seq2[llm.Event, error]
