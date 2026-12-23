package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func isCompactionRequest(req llm.Request) bool {
	return strings.Contains(req.System, "code review conversation compaction assistant")
}

func prefixFingerprint(t *testing.T, msgs []llm.Message) [sha256.Size]byte {
	t.Helper()
	type snapshot struct {
		Messages []llm.Message `json:"messages"`
		Marks    [][2]int      `json:"marks"`
	}
	raw, err := json.Marshal(snapshot{
		Messages: msgs,
		Marks:    ExtractCacheMarks(msgs),
	})
	if err != nil {
		t.Fatalf("marshal prefix: %v", err)
	}
	return sha256.Sum256(raw)
}

func assertStrictRoleAlternation(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Role == msgs[i-1].Role {
			t.Fatalf("adjacent identical roles %q at indices %d and %d", msgs[i].Role, i-1, i)
		}
	}
}

func toolRoundEvents(callID, name, args string, promptTokens int) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: callID, Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 0, Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0}},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: promptTokens, Output: 20}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func multiToolRoundEvents(id1, id2 string, promptTokens int) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, Text: "inspecting two files", Signature: "sig-" + id1, Complete: true}},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 1, ID: id1, Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 1, Args: `{"path":"a.go"}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1}},
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 2, ID: id2, Name: "read_file"}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: 2, Args: `{"path":"b.go"}`}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 2}},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: promptTokens, Output: 30}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}

func verboseReadTool(size int) Tool {
	return testTool{
		name:   "read_file",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`,
		out:    strings.Repeat("line of source code with detailed context\n", max(1, size/42)),
	}
}

type routerStreamer struct {
	mu           sync.Mutex
	mainCalls    int
	compactCalls int
	mainReqs     []llm.Request
	compactReqs  []llm.Request
	onMain       func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error)
	onCompact    func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error)
}

func (r *routerStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	if isCompactionRequest(req) {
		r.mu.Lock()
		r.compactCalls++
		call := r.compactCalls
		r.compactReqs = append(r.compactReqs, req)
		fn := r.onCompact
		r.mu.Unlock()
		return func(yield func(llm.Event, error) bool) {
			events, err := fn(ctx, call, req)
			if err != nil {
				for _, ev := range events {
					if !yield(ev, nil) {
						return
					}
				}
				yield(llm.Event{}, err)
				return
			}
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}

	r.mu.Lock()
	r.mainCalls++
	call := r.mainCalls
	r.mainReqs = append(r.mainReqs, req)
	fn := r.onMain
	r.mu.Unlock()
	return func(yield func(llm.Event, error) bool) {
		events, err := fn(ctx, call, req)
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestCompactionPreservesFrozenPrefixByteIdentical(t *testing.T) {
	t.Run("L1_L2_initial_only", func(t *testing.T) {
		initial := []llm.Part{
			{Kind: llm.PartText, Text: "L1 repository rules", Cache: true},
			{Kind: llm.PartText, Text: "L2 change diff payload", Cache: true},
			{Kind: llm.PartText, Text: "Task instructions"},
		}
		wantPrefix := prefixFingerprint(t, []llm.Message{{Role: "user", Parts: initial}})

		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
				case 2:
					return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 400), nil
				case 3:
					return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 850), nil
				default:
					return textEvents("final answer", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "### Tool Conclusions\n- Read a.go\n### Current Focus\nCheck c.go"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 15}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "L0 system",
			SessionID:     "sess-1",
			Tools:         []Tool{verboseReadTool(450)},
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, initial)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 1 {
			t.Fatalf("expected 1 compaction, got %d", res.Stats.Compactions)
		}
		if rs.compactCalls != 1 {
			t.Fatalf("expected 1 compaction LLM call, got %d", rs.compactCalls)
		}
		if rs.compactReqs[0].SessionID != "sess-1:compact" {
			t.Fatalf("compaction SessionID = %q, want sess-1:compact", rs.compactReqs[0].SessionID)
		}
		if len(rs.mainReqs) != 4 {
			t.Fatalf("expected 4 main requests, got %d", len(rs.mainReqs))
		}

		postCompact := rs.mainReqs[3].Messages
		assertStrictRoleAlternation(t, postCompact)
		gotPrefix := prefixFingerprint(t, postCompact[:1])
		if gotPrefix != wantPrefix {
			t.Fatalf("Zone 1 frozen prefix was mutated! hash mismatch")
		}
		// Because Zone 1 ends with user, a non-cached synthetic assistant ack sits at index 1
		// and the new summary user message sits at index 2.
		if !isCompactionAckMsg(postCompact[1]) || postCompact[1].Parts[0].Cache {
			t.Fatalf("expected non-cached synthetic assistant ack at index 1, got %+v", postCompact[1])
		}
		if postCompact[2].Role != "user" {
			t.Fatalf("expected summary message at index 2 to have role=user, got %q", postCompact[2].Role)
		}
		if len(postCompact[2].Parts) != 1 || postCompact[2].Parts[0].Cache {
			t.Fatalf("summary message must have 1 non-cached part, got %+v", postCompact[2].Parts)
		}
		if !strings.Contains(postCompact[2].Parts[0].Text, compactionSummaryOpenTag) || !strings.Contains(postCompact[2].Parts[0].Text, "### Tool Conclusions") {
			t.Fatalf("unexpected summary text: %q", postCompact[2].Parts[0].Text)
		}
		if !hasValidToolPairs(postCompact[1:]) {
			t.Fatalf("invalid tool pairs after compaction")
		}
		// 3 rounds -> keep K=2 (c2, c3) in Zone 3 -> 1 (frozen) + 2 (ack + summary) + 4 (2 rounds * 2 msgs) = 7
		if len(postCompact) != 7 {
			t.Fatalf("expected 7 messages after compaction, got %d", len(postCompact))
		}
	})

	t.Run("survey_history_plus_direction_task", func(t *testing.T) {
		history := []llm.Message{
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartText, Text: "L1 repo rules"},
				{Kind: llm.PartText, Text: "L2 change diff", Cache: true},
				{Kind: llm.PartText, Text: "survey task"},
			}},
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Protocol: llm.ProtocolAnthropic, Text: "survey think", Signature: "sig-survey"}},
				{Kind: llm.PartText, Text: "survey findings", Cache: true},
			}},
		}
		directionTask := []llm.Part{{Kind: llm.PartText, Text: "Direction 1 task"}}
		expectedFrozen := append(CloneMessagesWithCacheMarks(history, ExtractCacheMarks(history)), llm.Message{Role: "user", Parts: directionTask})
		wantPrefix := prefixFingerprint(t, expectedFrozen)

		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("d1", "read_file", `{"path":"x.go"}`, 300), nil
				case 2:
					return toolRoundEvents("d2", "read_file", `{"path":"y.go"}`, 400), nil
				case 3:
					return toolRoundEvents("d3", "read_file", `{"path":"z.go"}`, 850), nil
				default:
					return textEvents(`{"findings":[]}`, "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked x.go"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 12}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "L0 system",
			Tools:         []Tool{verboseReadTool(2000)},
			History:       history,
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, directionTask)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 1 {
			t.Fatalf("expected 1 compaction, got %d", res.Stats.Compactions)
		}
		postCompact := rs.mainReqs[3].Messages
		assertStrictRoleAlternation(t, postCompact)
		frozenEnd := len(history) + 1
		if len(postCompact) <= frozenEnd+1 {
			t.Fatalf("expected messages beyond frozenEnd=%d, got %d", frozenEnd, len(postCompact))
		}
		gotPrefix := prefixFingerprint(t, postCompact[:frozenEnd])
		if gotPrefix != wantPrefix {
			t.Fatalf("Survey + DirectionTask Zone 1 prefix mutated! hash mismatch")
		}
		if !isCompactionAckMsg(postCompact[frozenEnd]) {
			t.Fatalf("expected synthetic assistant ack at frozenEnd=%d, got %+v", frozenEnd, postCompact[frozenEnd])
		}
		if postCompact[frozenEnd+1].Role != "user" || !strings.Contains(postCompact[frozenEnd+1].Parts[0].Text, compactionSummaryOpenTag) {
			t.Fatalf("expected summary user message at frozenEnd+1=%d, got %+v", frozenEnd+1, postCompact[frozenEnd+1])
		}
		if postCompact[frozenEnd+2].Role != "assistant" {
			t.Fatalf("expected Zone 3 to start with assistant message, got %q", postCompact[frozenEnd+2].Role)
		}
	})

	t.Run("history_ending_with_assistant_inserts_bare_user_summary", func(t *testing.T) {
		zone1 := []llm.Message{
			llm.TextMessage("user", "L1/L2"),
			llm.TextMessage("assistant", "survey"),
		}
		inserted := buildZone2Insertion(zone1, "### Completed\n- a.go")
		if len(inserted) != 1 || inserted[0].Role != "user" {
			t.Fatalf("expected single user summary when Zone 1 ends with assistant, got %+v", inserted)
		}
	})
}

func TestCompactionPreservesToolCallResultBoundaryInZone3(t *testing.T) {
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return multiToolRoundEvents("r1-a", "r1-b", 300), nil
			case 2:
				return multiToolRoundEvents("r2-a", "r2-b", 450), nil
			case 3:
				return multiToolRoundEvents("r3-a", "r3-b", 550), nil
			case 4:
				return multiToolRoundEvents("r4-a", "r4-b", 850), nil
			default:
				return textEvents("done", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked rounds 1 and 2"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 60, Output: 10}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(1500)},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 {
		t.Fatalf("expected 1 compaction, got %d", res.Stats.Compactions)
	}

	postCompact := rs.mainReqs[4].Messages
	assertStrictRoleAlternation(t, postCompact)
	if !hasValidToolPairs(postCompact[1:]) {
		t.Fatalf("post-compaction messages have mismatched tool_use/tool_result pairs")
	}
	// Index 0 = frozen user, index 1 = synth assistant ack, index 2 = summary user, index 3+ = Zone 3
	zone3 := postCompact[3:]
	if len(zone3) < 2 || len(zone3)%2 != 0 {
		t.Fatalf("expected complete assistant+user round pairs in Zone 3, got %d messages", len(zone3))
	}
	for i := 0; i < len(zone3); i += 2 {
		if zone3[i].Role != "assistant" || zone3[i+1].Role != "user" {
			t.Fatalf("round at %d has roles (%q, %q), want (assistant, user)", i, zone3[i].Role, zone3[i+1].Role)
		}
		uses := toolUses(zone3[i])
		if len(uses) != 2 {
			t.Fatalf("expected 2 parallel tool_use calls in round %d, got %d", i, len(uses))
		}
		if len(zone3[i+1].Parts) != 2 {
			t.Fatalf("expected 2 tool_result parts in round %d, got %d", i, len(zone3[i+1].Parts))
		}
		for j, u := range uses {
			tr := zone3[i+1].Parts[j].ToolResult
			if tr == nil || tr.ToolUseID != u.ID {
				t.Fatalf("tool_result[%d] ID mismatch: got %+v, want %q", j, tr, u.ID)
			}
		}
	}
	lastAsst := zone3[len(zone3)-2]
	uses := toolUses(lastAsst)
	if uses[0].ID != "r4-a" || uses[1].ID != "r4-b" {
		t.Fatalf("expected latest round r4-a/r4-b in Zone 3 tail, got %s/%s", uses[0].ID, uses[1].ID)
	}
}

func TestCompactionSoftThresholdAsyncAndApply(t *testing.T) {
	asyncStarted := make(chan struct{})
	releaseAsync := make(chan struct{})

	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("t1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				// 65% >= 60% soft threshold, < 80% hard threshold -> triggers async compaction
				return toolRoundEvents("t2", "read_file", `{"path":"b.go"}`, 650), nil
			case 3:
				select {
				case <-asyncStarted:
				case <-time.After(2 * time.Second):
					return nil, errors.New("async compaction did not start after 60% turn")
				}
				close(releaseAsync)
				time.Sleep(25 * time.Millisecond)
				return toolRoundEvents("t3", "read_file", `{"path":"c.go"}`, 700), nil
			default:
				return textEvents("all done", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			close(asyncStarted)
			select {
			case <-releaseAsync:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Tool Conclusions\n- Read a.go in turn 1"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 45, Output: 11}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	initial := []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "task"},
	}
	wantPrefix := prefixFingerprint(t, []llm.Message{{Role: "user", Parts: initial}})

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, initial)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 {
		t.Fatalf("expected 1 async compaction applied, got %d", res.Stats.Compactions)
	}
	if rs.compactCalls != 1 {
		t.Fatalf("expected 1 compaction call, got %d", rs.compactCalls)
	}
	turn4Msgs := rs.mainReqs[3].Messages
	assertStrictRoleAlternation(t, turn4Msgs)
	if got := prefixFingerprint(t, turn4Msgs[:1]); got != wantPrefix {
		t.Fatalf("Zone 1 prefix mutated during async compaction")
	}
	if !isCompactionAckMsg(turn4Msgs[1]) || !isCompactionSummaryMsg(turn4Msgs[2]) {
		t.Fatalf("expected bridge+summary at indices 1..2 in Turn 4, got %+v", turn4Msgs[1:3])
	}
	lastAsst := turn4Msgs[len(turn4Msgs)-2]
	if uses := toolUses(lastAsst); len(uses) != 1 || uses[0].ID != "t3" {
		t.Fatalf("expected Turn 3 suffix (t3) preserved after async apply, got %+v", uses)
	}
	if !hasValidToolPairs(turn4Msgs[1:]) {
		t.Fatalf("invalid tool pairs after async compaction apply")
	}
}

func TestCompactionHardThresholdSyncBeforeLimitReminder(t *testing.T) {
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 400), nil
			case 3:
				return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 920), nil
			case 4:
				if req.ToolChoice == llm.ToolChoiceNone {
					return nil, errors.New("limit reminder should not have forced ToolChoiceNone after successful compaction")
				}
				return toolRoundEvents("c4", "read_file", `{"path":"d.go"}`, 450), nil
			default:
				return textEvents("completed investigation", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Inspected a.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, Output: 10}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2500)},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 {
		t.Fatalf("expected 1 compaction, got %d", res.Stats.Compactions)
	}
	if res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonNone {
		t.Fatalf("LimitReminderFired=%v StopReason=%q should remain unset after compaction rescue", res.Stats.LimitReminderFired, res.Stats.StopReason)
	}
	if res.Text != "completed investigation" {
		t.Fatalf("unexpected final text %q", res.Text)
	}
}

func TestCompactionExceedsSixInLongLoop(t *testing.T) {
	// Verify long agent loops can compact more than 6 times without hitting an arbitrary cap.
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			if call <= 16 {
				promptTok := 300
				if call%2 == 0 {
					promptTok = 850 // trigger sync compaction on turns 2, 4, 6, 8, 10, 12, 14, 16
				}
				return toolRoundEvents(fmt.Sprintf("c%d", call), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, call), promptTok), nil
			}
			return textEvents("finished long loop", "stop"), nil
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: fmt.Sprintf("### Completed\n- Pass %d", call)},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 30, Output: 8}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      25,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions < 7 {
		t.Fatalf("expected at least 7 compactions in long loop, got %d", res.Stats.Compactions)
	}
}

func TestCompactionRetriesTransientErrorAndRecoversAfterCooldown(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	t.Run("transient_503_retried_and_succeeds", func(t *testing.T) {
		var attempts int
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
				case 2:
					return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 850), nil
				default:
					return textEvents("done", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				attempts++
				if attempts < 3 {
					return []llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10}}}, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
				}
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 10}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "system",
			Tools:         []Tool{verboseReadTool(2000)},
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 1 || attempts != 3 {
			t.Fatalf("expected compaction to succeed on 3rd retry attempt, compactions=%d attempts=%d", res.Stats.Compactions, attempts)
		}
		// Failed attempts' partial usage (10+10) + successful compaction (40+10) must all be accounted.
		wantTotal := (300 + 20) + (850 + 20) + (10 + 10 + 40 + 10) + (10 + 2)
		if res.Usage.Total() != wantTotal {
			t.Fatalf("res.Usage.Total() = %d, want %d", res.Usage.Total(), wantTotal)
		}
	})

	t.Run("cooldown_recovers_after_transient_outage", func(t *testing.T) {
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
				case 2, 3, 4, 5, 6, 7:
					// Turns 2 & 3 fail (entering 3-turn cooldown on turns 4, 5, 6), Turn 7 recovers!
					return toolRoundEvents(fmt.Sprintf("c%d", call), "read_file", fmt.Sprintf(`{"path":"f%d.go"}`, call), 820), nil
				default:
					return textEvents("recovered", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				if call <= 2 {
					return nil, errors.New("non-retryable compaction error")
				}
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "### Completed\n- Recovered compaction"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 10}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "system",
			Tools:         []Tool{verboseReadTool(2000)},
			MaxTurns:      15,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 1 || rs.compactCalls != 3 {
			t.Fatalf("expected cooldown recovery after 2 failures + 3 cooldown turns, got compactions=%d calls=%d", res.Stats.Compactions, rs.compactCalls)
		}
	})
}

func TestCompactionSkipsSmallZone2WithoutCountingFailure(t *testing.T) {
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"tiny.go"}`, 300), nil
			case 2:
				// Zone 2 (c1) is tiny (~20 tokens < compactionMinZone2Tokens) -> skip without failure!
				return toolRoundEvents("c2", "read_file", `{"path":"tiny2.go"}`, 820), nil
			default:
				return textEvents("done", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return nil, errors.New("should not call compaction LLM when Zone 2 is below minimum token floor")
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{testTool{name: "read_file", schema: `{"type":"object","properties":{"path":{"type":"string"}}}`, out: "tiny"}},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rs.compactCalls != 0 || res.Stats.Compactions != 0 {
		t.Fatalf("expected 0 compaction calls for tiny Zone 2, got calls=%d compactions=%d", rs.compactCalls, res.Stats.Compactions)
	}
}

func TestCompactionAsyncStaleSnapshotDiscarded(t *testing.T) {
	c := newCompactionController(nil, RunConfig{ContextWindow: 1000}, 1, 0)
	c.generation = 2

	done := make(chan struct{})
	close(done)
	c.pending = &asyncCompactionJob{
		done:        done,
		cancel:      func() {},
		snapshotLen: 5,
		generation:  1,
		res: compactionCallResult{
			rebuilt:       []llm.Message{llm.TextMessage("user", "frozen"), llm.TextMessage("assistant", compactionAckText), buildCompactionSummaryMessage("stale")},
			frozenEnd:     1,
			compressEnd:   3,
			insertedCount: 2,
			beforeEst:     500,
			afterEst:      100,
		},
	}

	msgs := []llm.Message{
		llm.TextMessage("user", "frozen"),
		llm.TextMessage("assistant", "a1"),
		llm.TextMessage("user", "u1"),
	}
	var reads []InlineRead
	var compactedReads []CompactedRead
	var compactedPages []ReadPage
	logged := len(msgs)
	stats := Stats{}

	applied := c.tryApplyPending(&msgs, &reads, &compactedReads, &compactedPages, &logged, &stats)
	if applied.applied {
		t.Fatalf("expected stale async compaction to be discarded")
	}
	if len(msgs) != 3 || stats.Compactions != 0 {
		t.Fatalf("messages or stats modified on stale discard: len=%d compactions=%d", len(msgs), stats.Compactions)
	}
}

func TestCompactionCancellationSafetyNoGoroutineLeak(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	compactEntered := make(chan struct{})
	var compactExited atomic.Bool

	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 650), nil
			default:
				<-compactEntered
				cancel()
				return nil, ctx.Err()
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			defer compactExited.Store(true)
			close(compactEntered)
			<-ctx.Done()
			return []llm.Event{
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 77, Output: 5}},
			}, ctx.Err()
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(ctx, rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !compactExited.Load() {
		t.Fatalf("async compaction goroutine was still running after Run returned (goroutine leak!)")
	}
	wantTotal := 320 + 670 + 82
	if res.Usage.Total() != wantTotal {
		t.Fatalf("res.Usage.Total() = %d, want %d (partial canceled compaction usage must be accounted)", res.Usage.Total(), wantTotal)
	}
}

func TestCompactionFailureAndNonShrinkingFallbackToLimitReminder(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	t.Run("compaction_error_falls_back_to_limit_reminder", func(t *testing.T) {
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
				case 2:
					return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 920), nil
				default:
					if req.ToolChoice != llm.ToolChoiceNone {
						return nil, fmt.Errorf("expected ToolChoiceNone on turn %d after failed compaction at 92%%", call)
					}
					return textEvents("wrapped up", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				return nil, &llm.HTTPError{StatusCode: 500, Body: "internal error"}
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "system",
			Tools:         []Tool{verboseReadTool(2000)},
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 0 {
			t.Fatalf("expected 0 compactions on error, got %d", res.Stats.Compactions)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
			t.Fatalf("expected LimitReminderFired=true StopReason=context_window fallback, got fired=%v reason=%q", res.Stats.LimitReminderFired, res.Stats.StopReason)
		}
	})

	t.Run("non_shrinking_summary_trips_circuit_breaker_no_loop", func(t *testing.T) {
		bloatedSummary := strings.Repeat("this summary is much longer than the original middle zone ", 120)
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
				case 2:
					return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 820), nil
				case 3:
					return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 850), nil
				case 4:
					return toolRoundEvents("c4", "read_file", `{"path":"d.go"}`, 920), nil
				default:
					return textEvents("done after breaker", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: bloatedSummary},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 200}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "system",
			Tools:         []Tool{verboseReadTool(500)},
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Stats.Compactions != 0 {
			t.Fatalf("expected 0 applied compactions, got %d", res.Stats.Compactions)
		}
		if rs.compactCalls != compactionMaxConsecutiveFailures {
			t.Fatalf("expected circuit breaker to stop after %d failed calls, got %d", compactionMaxConsecutiveFailures, rs.compactCalls)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
			t.Fatalf("expected fallback to LimitReminderFired=true StopReason=context_window, got %+v", res.Stats)
		}
	})

	t.Run("insufficient_rounds_falls_back_cleanly", func(t *testing.T) {
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 920), nil
				default:
					return textEvents("done", "stop"), nil
				}
			},
			onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				return nil, errors.New("compaction must not be called with fewer than 2 rounds")
			},
		}

		cfg := RunConfig{
			Model:         "test-model",
			System:        "system",
			Tools:         []Tool{verboseReadTool(2000)},
			MaxTurns:      10,
			ContextWindow: 1000,
		}
		res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if rs.compactCalls != 0 {
			t.Fatalf("expected 0 compaction calls with only 1 round, got %d", rs.compactCalls)
		}
		if !res.Stats.LimitReminderFired || res.Stats.StopReason != StopReasonContextWindow {
			t.Fatalf("expected LimitReminderFired=true StopReason=context_window fallback with 1 round at 92%%")
		}
	})
}

func TestCompactionUsageAccounting(t *testing.T) {
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 850), nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "done"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 200, Output: 25}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 120, CacheWrite: 30, Output: 40}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      10,
		ContextWindow: 1000,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	want := llm.Usage{
		UncachedInput: 300 + 850 + 120 + 100,
		CacheRead:     200,
		CacheWrite:    30,
		Output:        20 + 20 + 40 + 25,
	}
	if res.Usage != want {
		t.Fatalf("res.Usage = %+v, want %+v", res.Usage, want)
	}
}

func TestCompactionRunsOnFormatRetryAtHardThresholdAndDrainsCheckpointUsage(t *testing.T) {
	var checkpoints []TurnCheckpoint
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 500), nil
			case 3:
				// Final reply attempt fails schema at 85% -> format retry must trigger compaction
				// AND checkpoint PriorUsage must include the compaction tokens!
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "not-json"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 850, Output: 15}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: `{"ok":true}`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 200, Output: 10}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go and b.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 90, Output: 15}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      10,
		ContextWindow: 1000,
		Finish: func(text string) (json.RawMessage, error) {
			if text == "not-json" {
				return nil, errors.New("bad json")
			}
			return json.RawMessage(text), nil
		},
		OnCheckpoint: func(cp TurnCheckpoint) {
			checkpoints = append(checkpoints, cp)
		},
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 || res.Stats.FormatRetries != 1 {
		t.Fatalf("expected 1 compaction and 1 format retry, got %+v", res.Stats)
	}
	if len(checkpoints) < 3 {
		t.Fatalf("expected at least 3 checkpoints, got %d", len(checkpoints))
	}
	// Checkpoint from turn 3 (format retry) must include compaction usage (90+15=105):
	// turn1(320) + turn2(520) + turn3(865) + compact(105) = 1810
	if got := checkpoints[2].PriorUsage.Total(); got != 1810 {
		t.Fatalf("format-retry checkpoint PriorUsage.Total() = %d, want 1810", got)
	}
}

func TestCompactionCheckpointRoundTripAndInlineReadRemap(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

	numberedFileTool := testTool{
		name:   "read_file",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`,
		out: "a.go (lines 1-20 of 20)\n" + func() string {
			var sb strings.Builder
			for i := 1; i <= 20; i++ {
				fmt.Fprintf(&sb, "%5d  func line%d() { /* verbose code line for compaction test */ }\n", i, i)
			}
			return sb.String()
		}(),
	}

	initial := []llm.Part{
		{Kind: llm.PartText, Text: "L1 repo rules", Cache: true},
		{Kind: llm.PartText, Text: "L2 diff", Cache: true},
		{Kind: llm.PartText, Text: "review task"},
	}
	wantPrefix := prefixFingerprint(t, []llm.Message{{Role: "user", Parts: initial}})

	var saved *TurnCheckpoint
	run1 := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 400), nil
			case 3:
				return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 850), nil
			default:
				return nil, &llm.HTTPError{StatusCode: 503, Body: "temporary"}
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 80, Output: 15}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg1 := RunConfig{
		Model:           "claude-sonnet-4-5",
		CheckpointModel: "anthropic/claude-sonnet-4-5",
		System:          "system",
		Tools:           []Tool{numberedFileTool},
		MaxTurns:        10,
		ContextWindow:   1000,
		OnCheckpoint: func(cp TurnCheckpoint) {
			raw, err := json.Marshal(cp)
			if err != nil {
				t.Fatalf("marshal checkpoint: %v", err)
			}
			var rt TurnCheckpoint
			if err := json.Unmarshal(raw, &rt); err != nil {
				t.Fatalf("unmarshal checkpoint: %v", err)
			}
			saved = &rt
		},
	}

	res1, err := Run(context.Background(), run1, cfg1, initial)
	if err == nil {
		t.Fatal("expected run 1 to fail on turn 4")
	}
	if saved == nil || saved.CompletedTurns != 3 || saved.Compactions != 1 {
		t.Fatalf("unexpected checkpoint: %+v", saved)
	}
	if len(saved.CompactedReads) != 1 || saved.CompactedReads[0] != (CompactedRead{Path: "a.go", First: 1, Last: 20}) {
		t.Fatalf("expected Zone 2 read provenance for a.go:1-20 in checkpoint, got %+v", saved.CompactedReads)
	}
	if res1.Usage.Total() != 1705 || saved.PriorUsage.Total() != 1705 {
		t.Fatalf("run1 usage=%d checkpoint prior=%d, want 1705", res1.Usage.Total(), saved.PriorUsage.Total())
	}

	// Run 2: Resume from checkpoint, execute 2 more rounds so a second compaction folds
	// the previous summary + earlier rounds while keeping Zone 1 byte-identical!
	run2 := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c4", "read_file", `{"path":"d.go"}`, 500), nil
			case 2:
				return toolRoundEvents("c5", "read_file", `{"path":"e.go"}`, 850), nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "resumed done"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			if !strings.Contains(req.Messages[0].Parts[0].Text, compactionSummaryOpenTag) {
				return nil, errors.New("expected prior summary in second compaction input")
			}
			if strings.Contains(req.Messages[0].Parts[0].Text, compactionAckText) {
				return nil, errors.New("synthetic assistant ack should be omitted from compaction input XML")
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go through d.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 60, Output: 14}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg2 := RunConfig{
		Model:           "claude-sonnet-4-5",
		CheckpointModel: "anthropic/claude-sonnet-4-5",
		System:          "system",
		Tools:           []Tool{numberedFileTool},
		MaxTurns:        10,
		ContextWindow:   1000,
		Resume:          saved,
	}
	res2, err := Run(context.Background(), run2, cfg2, initial)
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if res2.Stats.Compactions != 2 {
		t.Fatalf("expected cumulative Compactions=2 across resume, got %d", res2.Stats.Compactions)
	}
	// Run 2 delta usage: turn 4 (500+20) + turn 5 (850+20) + compact 2 (60+14) + turn 6 (100+20) = 1584
	if res2.Usage.Total() != 1584 {
		t.Fatalf("run2 delta usage = %d, want 1584", res2.Usage.Total())
	}
	assertStrictRoleAlternation(t, run2.mainReqs[2].Messages)
	if got := prefixFingerprint(t, run2.mainReqs[2].Messages[:1]); got != wantPrefix {
		t.Fatalf("Zone 1 prefix mutated across checkpoint resume + 2nd compaction")
	}

	// Verify remapInlineReads shifts Zone 3 indices by insertedCount=2 and drops Zone 2 indices.
	remapped := remapInlineReads([]InlineRead{
		{Message: 0, CallID: "frozen"},
		{Message: 2, CallID: "compacted"},
		{Message: 4, CallID: "kept-1"},
		{Message: 6, CallID: "kept-2"},
	}, 1, 3, 2)
	if len(remapped) != 3 {
		t.Fatalf("expected 3 remapped reads, got %+v", remapped)
	}
	if remapped[0].Message != 0 || remapped[1].Message != 4 || remapped[2].Message != 6 {
		t.Fatalf("unexpected remapped message indices: %+v", remapped)
	}
}

func TestBuildCompactionContextXMLWellFormedAndWithinBudget(t *testing.T) {
	// Mix 2-byte (Latin/Cyrillic) and 3-byte (CJK) UTF-8 across many messages.
	msgs := []llm.Message{
		buildCompactionSummaryMessage("prior summary kept"),
	}
	for i := 0; i < 12; i++ {
		msgs = append(msgs,
			llm.Message{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: fmt.Sprintf("id-%d", i), Name: "read_file", Args: json.RawMessage(`{"path":"pkg/file.go"}`)}}}},
			llm.Message{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: fmt.Sprintf("id-%d", i), Content: strings.Repeat("Привет мир 你好世界 code line ", 40)}}}},
		)
	}

	budget := 350
	xml := buildCompactionContextXML(msgs, budget)
	if !strings.HasPrefix(xml, "Compress the following") || !strings.Contains(xml, "<conversation_history>\n") || !strings.HasSuffix(xml, "</conversation_history>") {
		t.Fatalf("XML outer framing broken: %q", xml)
	}
	if strings.Count(xml, "<message ") != strings.Count(xml, "</message>") {
		t.Fatalf("unbalanced <message> tags: open=%d close=%d", strings.Count(xml, "<message "), strings.Count(xml, "</message>"))
	}
	if !strings.Contains(xml, "<omitted count=") {
		t.Fatalf("expected <omitted> marker when dropping oldest messages for tight budget")
	}
	if !strings.Contains(xml, "prior summary kept") {
		t.Fatalf("expected leading prior summary to be preserved when dropping middle messages")
	}
	if got := estimateTextTokens(xml); got > budget {
		t.Fatalf("estimated XML tokens %d exceeded budget %d", got, budget)
	}
}

func TestCompactionSanitizesDanglingDedupReceiptsInZone3(t *testing.T) {
	fullRead := "a.go (lines 1-20 of 20)\n" + strings.Repeat("    1  some long source line content for dedup threshold\n", 12)
	receiptA := "[Unchanged in context: a.go lines 1-20 (of 20 lines) are identical to the earlier read of lines 1-20 above.]\n"
	receiptB := "[Unchanged in context: b.go lines 1-20 (of 20 lines) are identical to the earlier read of lines 1-20 above.]\n"

	// Zone 1 holds an intact read of b.go; a.go was only in compacted Zone 2!
	zone1 := []llm.Message{
		llm.TextMessage("user", "task"),
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "z1", Name: "read_file", Args: json.RawMessage(`{"path":"b.go"}`)}}}},
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "z1", Content: strings.Replace(fullRead, "a.go", "b.go", 1)}}}},
	}
	zone3 := []llm.Message{
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "z3a", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
			{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "z3b", Name: "read_file", Args: json.RawMessage(`{"path":"b.go"}`)}},
		}},
		{Role: "user", Parts: []llm.Part{
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "z3a", Content: receiptA}},
			{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "z3b", Content: receiptB}},
		}},
	}

	sanitized := sanitizeDanglingDedupReceipts(zone1, zone3)
	gotA := sanitized[1].Parts[0].ToolResult.Content
	gotB := sanitized[1].Parts[1].ToolResult.Content
	if strings.Contains(gotA, "[Unchanged in context:") || !strings.Contains(gotA, "compacted into the summary above") {
		t.Fatalf("expected dangling receipt for compacted a.go to be rewritten, got %q", gotA)
	}
	if gotB != receiptB {
		t.Fatalf("expected surviving Zone 1 receipt for b.go to stay intact, got %q", gotB)
	}
	// Caller slice must not be mutated.
	if zone3[1].Parts[0].ToolResult.Content != receiptA {
		t.Fatalf("sanitizeDanglingDedupReceipts mutated input slice")
	}
}

func TestCompactionRespectsAsyncSlotAdmission(t *testing.T) {
	// When TryAcquireAsyncCompactionSlot returns nil (worker pool at max_concurrency),
	// 60% soft threshold must NOT launch background compaction, while 80% hard threshold
	// still runs synchronous compaction sequentially on the agent's own slot.
	var tryCalls int
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				// 65%: soft threshold denied by slot admission -> no async compaction!
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 650), nil
			case 3:
				// Verify no compaction has run yet before hard threshold.
				if rsCompact := call; rsCompact == 3 {
					// 85%: hard threshold -> runs synchronous compaction!
					return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 850), nil
				}
				return textEvents("done", "stop"), nil
			default:
				return textEvents("done", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Sync compaction only"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 10}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:         "test-model",
		System:        "system",
		Tools:         []Tool{verboseReadTool(2000)},
		MaxTurns:      10,
		ContextWindow: 1000,
		TryAcquireAsyncCompactionSlot: func() func() {
			tryCalls++
			return nil // pool full (e.g. max_concurrency == 1)
		},
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if tryCalls != 1 {
		t.Fatalf("expected TryAcquireAsyncCompactionSlot called once at 65%%, got %d", tryCalls)
	}
	if res.Stats.Compactions != 1 || rs.compactCalls != 1 {
		t.Fatalf("expected 1 sync compaction at 85%% fallback, got compactions=%d calls=%d", res.Stats.Compactions, rs.compactCalls)
	}
}

func TestCompactionCustomRatiosAndModelWindow(t *testing.T) {
	// Verify Survey-style calibration (Soft=0.75, Hard=0.85, CompactionModelWindow=2000)
	// does NOT trigger at 65% of ContextWindow, triggers sync at 86%, and passes
	// CompactionModelWindow-scaled MaxTokens to the summarizer.
	rs := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c1", "read_file", `{"path":"a.go"}`, 300), nil
			case 2:
				// 65% < custom 75% soft ratio -> must NOT trigger compaction!
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 650), nil
			case 3:
				// 86% >= custom 85% hard ratio -> triggers sync compaction!
				return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 860), nil
			default:
				return textEvents("done", "stop"), nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			// CompactionModelWindow=4000 -> quarter=1000 (vs ContextWindow=1000 -> quarter=250)
			if req.MaxTokens != 1000 {
				return nil, fmt.Errorf("expected MaxTokens=1000 from CompactionModelWindow=4000, got %d", req.MaxTokens)
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, Output: 10}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg := RunConfig{
		Model:                 "test-model",
		System:                "system",
		Tools:                 []Tool{verboseReadTool(2000)},
		MaxTurns:              10,
		ContextWindow:         1000,
		CompactionModelWindow: 4000,
		CompactionSoftRatio:   0.75,
		CompactionHardRatio:   0.85,
	}
	res, err := Run(context.Background(), rs, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Stats.Compactions != 1 || rs.compactCalls != 1 {
		t.Fatalf("expected exactly 1 compaction at 86%%, got compactions=%d calls=%d", res.Stats.Compactions, rs.compactCalls)
	}
}

func TestCleanCompactionSummary(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain_markdown",
			in:   "  ### Current Focus\nCheck auth.go  ",
			want: "### Current Focus\nCheck auth.go",
		},
		{
			name: "outer_markdown_fence",
			in:   "```markdown\n### Completed\n- a.go\n```",
			want: "### Completed\n- a.go",
		},
		{
			name: "strip_think_block",
			in:   "<think>internal chain of thought</think>\n### Completed\n- b.go",
			want: "### Completed\n- b.go",
		},
		{
			name: "unclosed_think_rejected",
			in:   "<think>cut off reasoning",
			want: "",
		},
		{
			name: "think_inside_fence",
			in:   "```\n<think>plan</think>\n### Pending\n- c.go\n```",
			want: "### Pending\n- c.go",
		},
		{
			name: "literal_think_tag_in_inline_code_preserved",
			in:   "### Tool Conclusions\n- Checked `stripThinkTags` handling of `<think>` and `</think>`",
			want: "### Tool Conclusions\n- Checked `stripThinkTags` handling of `<think>` and `</think>`",
		},
		{
			name: "literal_inline_think_tag_in_prose_preserved",
			in:   "### Tool Conclusions\n- Parser handles <think> and </think> markers in prose without dropping text",
			want: "### Tool Conclusions\n- Parser handles <think> and </think> markers in prose without dropping text",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanCompactionSummary(tc.in); got != tc.want {
				t.Fatalf("cleanCompactionSummary(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
