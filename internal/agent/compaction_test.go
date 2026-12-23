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
			Tools:         []Tool{verboseReadTool(400)},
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
		gotPrefix := prefixFingerprint(t, postCompact[:1])
		if gotPrefix != wantPrefix {
			t.Fatalf("Zone 1 frozen prefix was mutated! hash mismatch")
		}
		if postCompact[1].Role != "user" {
			t.Fatalf("expected summary message at index 1 to have role=user, got %q", postCompact[1].Role)
		}
		if len(postCompact[1].Parts) != 1 || postCompact[1].Parts[0].Cache {
			t.Fatalf("summary message must have 1 non-cached part, got %+v", postCompact[1].Parts)
		}
		if !strings.Contains(postCompact[1].Parts[0].Text, compactionSummaryOpenTag) || !strings.Contains(postCompact[1].Parts[0].Text, "### Tool Conclusions") {
			t.Fatalf("unexpected summary text: %q", postCompact[1].Parts[0].Text)
		}
		if !hasValidToolPairs(postCompact[1:]) {
			t.Fatalf("invalid tool pairs after compaction")
		}
		// 3 rounds -> keep K=2 (c2, c3) in Zone 3 -> 1 (frozen) + 1 (summary) + 4 (2 rounds * 2 msgs) = 6
		if len(postCompact) != 6 {
			t.Fatalf("expected 6 messages after compaction, got %d", len(postCompact))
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
		frozenEnd := len(history) + 1
		if len(postCompact) <= frozenEnd {
			t.Fatalf("expected messages beyond frozenEnd=%d, got %d", frozenEnd, len(postCompact))
		}
		gotPrefix := prefixFingerprint(t, postCompact[:frozenEnd])
		if gotPrefix != wantPrefix {
			t.Fatalf("Survey + DirectionTask Zone 1 prefix mutated! hash mismatch")
		}
		if postCompact[frozenEnd].Role != "user" || !strings.Contains(postCompact[frozenEnd].Parts[0].Text, compactionSummaryOpenTag) {
			t.Fatalf("expected summary user message right after frozenEnd=%d, got %+v", frozenEnd, postCompact[frozenEnd])
		}
		if postCompact[frozenEnd+1].Role != "assistant" {
			t.Fatalf("expected Zone 3 to start with assistant message, got %q", postCompact[frozenEnd+1].Role)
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
	if !hasValidToolPairs(postCompact[1:]) {
		t.Fatalf("post-compaction messages have mismatched tool_use/tool_result pairs")
	}
	// Verify every tool_use in Zone 3 has its matching tool_result in the immediately following user message,
	// and that rounds 3 & 4 (or at least round 4 if tail budget trimmed K=2->1) are intact.
	zone3 := postCompact[2:]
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
	// Ensure most recent round (r4-a, r4-b) is always preserved at the tail.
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
				// Verify async compaction started in background AND did NOT block Turn 3!
				select {
				case <-asyncStarted:
				case <-time.After(2 * time.Second):
					return nil, errors.New("async compaction did not start after 60% turn")
				}
				// Release async compaction so it finishes during Turn 3 and gets applied cleanly before Turn 4.
				close(releaseAsync)
				// Give the goroutine a brief moment to complete before Turn 3 returns.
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
	// Turn 3 sent uncompacted messages (non-blocking), Turn 4 received compacted messages + Turn 3 suffix!
	turn4Msgs := rs.mainReqs[3].Messages
	if got := prefixFingerprint(t, turn4Msgs[:1]); got != wantPrefix {
		t.Fatalf("Zone 1 prefix mutated during async compaction")
	}
	if turn4Msgs[1].Role != "user" || !strings.Contains(turn4Msgs[1].Parts[0].Text, compactionSummaryOpenTag) {
		t.Fatalf("expected summary message at index 1 in Turn 4, got %+v", turn4Msgs[1])
	}
	// Verify Turn 3's tool call ("t3") appended after snapshot was preserved intact at the tail!
	lastAsst := turn4Msgs[len(turn4Msgs)-2]
	if uses := toolUses(lastAsst); len(uses) != 1 || uses[0].ID != "t3" {
		t.Fatalf("expected Turn 3 suffix (t3) preserved after async apply, got %+v", uses)
	}
	if !hasValidToolPairs(turn4Msgs[1:]) {
		t.Fatalf("invalid tool pairs after async compaction apply")
	}
}

func TestCompactionHardThresholdSyncBeforeLimitReminder(t *testing.T) {
	// Even when prompt tokens jump straight to 92% (>= 90%), sync compaction runs FIRST,
	// shrinks context below 90%, and prevents premature LimitReminderFired!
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
				// Verify ToolChoice was NOT forced to none because compaction rescued us!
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
	if res.Stats.LimitReminderFired {
		t.Fatalf("LimitReminderFired should be false when sync compaction rescues context below 90%%")
	}
	if res.Text != "completed investigation" {
		t.Fatalf("unexpected final text %q", res.Text)
	}
}

func TestCompactionAsyncStaleSnapshotDiscarded(t *testing.T) {
	c := newCompactionController(nil, RunConfig{ContextWindow: 1000}, 1, 0)
	c.generation = 2 // already moved past generation 1

	done := make(chan struct{})
	close(done)
	c.pending = &asyncCompactionJob{
		done:        done,
		cancel:      func() {},
		snapshotLen: 5,
		generation:  1, // stale!
		res: compactionCallResult{
			rebuilt:     []llm.Message{llm.TextMessage("user", "frozen"), buildCompactionSummaryMessage("stale")},
			frozenEnd:   1,
			compressEnd: 3,
			beforeEst:   500,
			afterEst:    100,
		},
	}

	msgs := []llm.Message{
		llm.TextMessage("user", "frozen"),
		llm.TextMessage("assistant", "a1"),
		llm.TextMessage("user", "u1"),
	}
	var reads []InlineRead
	logged := len(msgs)
	stats := Stats{}

	applied := c.tryApplyPending(&msgs, &reads, &logged, &stats)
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
				// Triggers async compaction at 65%
				return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 650), nil
			default:
				// Wait for async compaction to be active, then cancel parent ctx
				<-compactEntered
				cancel()
				return nil, ctx.Err()
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			defer compactExited.Store(true)
			close(compactEntered)
			<-ctx.Done()
			// Emit partial usage before returning ctx.Err() to verify usage accounting on cancel.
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
	// Main turn 1 (300+20) + turn 2 (650+20) + partial compaction usage (77+5) = 1072
	wantTotal := 320 + 670 + 82
	if res.Usage.Total() != wantTotal {
		t.Fatalf("res.Usage.Total() = %d, want %d (partial canceled compaction usage must be accounted)", res.Usage.Total(), wantTotal)
	}
}

func TestCompactionFailureAndNonShrinkingFallbackToLimitReminder(t *testing.T) {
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
		if !res.Stats.LimitReminderFired {
			t.Fatalf("expected LimitReminderFired=true fallback when compaction fails at 92%%")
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
					// 82%: attempt 1 fails shrinkage check
					return toolRoundEvents("c2", "read_file", `{"path":"b.go"}`, 820), nil
				case 3:
					// 85%: attempt 2 fails shrinkage check -> circuit breaker trips!
					return toolRoundEvents("c3", "read_file", `{"path":"c.go"}`, 850), nil
				case 4:
					// 92%: circuit breaker is open -> must NOT call compaction again; fires limit reminder!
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
		if !res.Stats.LimitReminderFired {
			t.Fatalf("expected fallback to LimitReminderFired=true")
		}
	})

	t.Run("insufficient_rounds_falls_back_cleanly", func(t *testing.T) {
		rs := &routerStreamer{
			onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
				switch call {
				case 1:
					// Only 1 round total -> cannot partition into Zone 2 + Zone 3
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
		if !res.Stats.LimitReminderFired {
			t.Fatalf("expected LimitReminderFired=true fallback with 1 round at 92%%")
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
	// Turn 1: in=300, out=20
	// Turn 2: in=850, out=20
	// Compact: in=120, cw=30, out=40
	// Turn 3: in=100, cr=200, out=25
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

func TestCompactionCheckpointRoundTripAndInlineReadRemap(t *testing.T) {
	prev := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = prev })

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
				// Triggers sync compaction (3 rounds -> compacts c1, keeps c2 & c3)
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
		Tools:           []Tool{verboseReadTool(2000)},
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
	// Run 1 usage includes turns 1-3 + compaction call: (300+20)+(400+20)+(850+20)+(80+15) = 1705
	if res1.Usage.Total() != 1705 || saved.PriorUsage.Total() != 1705 {
		t.Fatalf("run1 usage=%d checkpoint prior=%d, want 1705", res1.Usage.Total(), saved.PriorUsage.Total())
	}

	// Run 2: Resume from checkpoint, run one more round at 85% to trigger a SECOND compaction
	// that folds the previous summary + c2, keeping Zone 1 byte-identical!
	run2 := &routerStreamer{
		onMain: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			switch call {
			case 1:
				return toolRoundEvents("c4", "read_file", `{"path":"d.go"}`, 850), nil
			default:
				return []llm.Event{
					{Kind: llm.EventTextDelta, Text: "resumed done"},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}},
					{Kind: llm.EventDone, StopReason: "stop"},
				}, nil
			}
		},
		onCompact: func(ctx context.Context, call int, req llm.Request) ([]llm.Event, error) {
			// Verify the previous summary was included in the compaction input XML!
			if !strings.Contains(req.Messages[0].Parts[0].Text, compactionSummaryOpenTag) {
				return nil, errors.New("expected prior summary in second compaction input")
			}
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "### Completed\n- Checked a.go and b.go"},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 60, Output: 14}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}, nil
		},
	}

	cfg2 := RunConfig{
		Model:           "claude-sonnet-4-5",
		CheckpointModel: "anthropic/claude-sonnet-4-5",
		System:          "system",
		Tools:           []Tool{verboseReadTool(2000)},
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
	// Run 2 delta usage: turn 4 (850+20) + compact 2 (60+14) + turn 5 (100+20) = 1064
	if res2.Usage.Total() != 1064 {
		t.Fatalf("run2 delta usage = %d, want 1064", res2.Usage.Total())
	}
	if got := prefixFingerprint(t, run2.mainReqs[1].Messages[:1]); got != wantPrefix {
		t.Fatalf("Zone 1 prefix mutated across checkpoint resume + 2nd compaction")
	}

	// Also verify remapInlineReads shifts Zone 3 indices and drops Zone 2 indices cleanly.
	remapped := remapInlineReads([]InlineRead{
		{Message: 0, CallID: "frozen"},
		{Message: 2, CallID: "compacted"},
		{Message: 4, CallID: "kept-1"},
		{Message: 6, CallID: "kept-2"},
	}, 1, 3)
	if len(remapped) != 3 {
		t.Fatalf("expected 3 remapped reads, got %+v", remapped)
	}
	if remapped[0].Message != 0 || remapped[1].Message != 3 || remapped[2].Message != 5 {
		t.Fatalf("unexpected remapped message indices: %+v", remapped)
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanCompactionSummary(tc.in); got != tc.want {
				t.Fatalf("cleanCompactionSummary(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
