package review

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

type fakeProbeController struct {
	mu             sync.Mutex
	endpoints      map[string]*fakeProbeEndpoint
	validatedCalls []string
	releasedCalls  []string
	onValidated    func(endpoint string, gen uint64)
}

type fakeProbeEndpoint struct {
	open      bool
	halfOpen  bool
	gen       uint64
	probeID   string
	probeGen  uint64
	attemptID string
}

func newFakeProbeController() *fakeProbeController {
	return &fakeProbeController{endpoints: make(map[string]*fakeProbeEndpoint)}
}

func (c *fakeProbeController) setHalfOpen(ep string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endpoints[ep] = &fakeProbeEndpoint{halfOpen: true, gen: gen}
}

func (c *fakeProbeController) setClaimedByOther(ep, owner string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endpoints[ep] = &fakeProbeEndpoint{halfOpen: true, gen: gen, probeID: owner, probeGen: gen}
}

func (c *fakeProbeController) setOpen(ep string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endpoints[ep] = &fakeProbeEndpoint{open: true, halfOpen: true, gen: gen}
}

func (c *fakeProbeController) forAttempt(attemptID string) EndpointProbeController {
	return &fakeAttemptProbeCtrl{root: c, attemptID: attemptID}
}

type fakeAttemptProbeCtrl struct {
	root      *fakeProbeController
	attemptID string
}

func (a *fakeAttemptProbeCtrl) Admit(endpoint string) EndpointAdmission {
	a.root.mu.Lock()
	defer a.root.mu.Unlock()
	ep := a.root.endpoints[endpoint]
	if ep == nil {
		return EndpointAdmission{Allowed: true}
	}
	if ep.open {
		return EndpointAdmission{Allowed: false, Generation: ep.gen}
	}
	if !ep.halfOpen {
		return EndpointAdmission{Allowed: true, Generation: ep.gen}
	}
	if ep.probeID == "" {
		ep.probeID = a.attemptID
		ep.probeGen = ep.gen
		return EndpointAdmission{Allowed: true, Probing: true, Generation: ep.gen}
	}
	if ep.probeID == a.attemptID {
		return EndpointAdmission{Allowed: true, Probing: true, Generation: ep.gen, LeaseGeneration: ep.probeGen}
	}
	return EndpointAdmission{Allowed: false, Generation: ep.gen}
}

func (a *fakeAttemptProbeCtrl) Release(endpoint string, generation uint64) {
	a.root.mu.Lock()
	defer a.root.mu.Unlock()
	ep := a.root.endpoints[endpoint]
	if ep == nil || ep.probeID != a.attemptID || ep.probeGen != generation {
		return
	}
	ep.probeID = ""
	ep.probeGen = 0
	a.root.releasedCalls = append(a.root.releasedCalls, endpoint)
}

func (a *fakeAttemptProbeCtrl) RecordValidatedTurn(endpoint string, generation uint64) {
	a.root.mu.Lock()
	ep := a.root.endpoints[endpoint]
	var cb func(string, uint64)
	if ep != nil && ep.gen == generation && !ep.open {
		ep.halfOpen = false
		ep.probeID = ""
		ep.probeGen = 0
		a.root.validatedCalls = append(a.root.validatedCalls, endpoint)
		cb = a.root.onValidated
	}
	a.root.mu.Unlock()
	if cb != nil {
		cb(endpoint, generation)
	}
}

type probeTool struct {
	name string
	gate <-chan struct{}
}

func (p probeTool) Name() string            { return p.name }
func (p probeTool) Description() string     { return "probe test tool" }
func (p probeTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p probeTool) Call(ctx context.Context, _ json.RawMessage) (string, error) {
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "ok", nil
}

type burstCheckingStreamer struct {
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int32
	turn1Start  chan struct{}
	turn1Go     chan struct{}
	turn1Once   sync.Once
	postEnter   chan struct{}
	postRelease chan struct{}
	toolName    string
}

func (s *burstCheckingStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	callNum := s.calls.Add(1)
	cur := s.inFlight.Add(1)
	for {
		prev := s.maxInFlight.Load()
		if cur <= prev || s.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func(yield func(llm.Event, error) bool) {
		defer s.inFlight.Add(-1)
		if callNum == 1 {
			s.turn1Once.Do(func() { close(s.turn1Start) })
			select {
			case <-s.turn1Go:
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			}
			// Valid tool-call turn on the first probe request.
			if s.toolName != "" {
				events := []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "call_1", Name: s.toolName}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{}`}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 5}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				}
				for _, ev := range events {
					if !yield(ev, nil) {
						return
					}
				}
				return
			}
		} else if s.postEnter != nil {
			select {
			case s.postEnter <- struct{}{}:
			default:
			}
			select {
			case <-s.postRelease:
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			}
		}
		for _, ev := range terminalEvents("", `{"ok":true}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestSameAttemptHalfOpenProbeSerializesUntilValidatedToolTurn(t *testing.T) {
	ctrl := newFakeProbeController()
	ctrl.setHalfOpen("p1/flaky", 3)
	validatedCh := make(chan struct{}, 1)
	ctrl.onValidated = func(endpoint string, gen uint64) {
		select {
		case validatedCh <- struct{}{}:
		default:
		}
	}

	ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-1"))
	gate := EndpointProbeFromContext(ctx)
	if adm := gate.Admit("p1/flaky"); !adm.Allowed || !adm.Probing {
		t.Fatalf("expected half-open admission, got %+v", adm)
	}

	toolGate := make(chan struct{})
	streamer := &burstCheckingStreamer{
		turn1Start:  make(chan struct{}),
		turn1Go:     make(chan struct{}),
		postEnter:   make(chan struct{}, 8),
		postRelease: make(chan struct{}),
		toolName:    "inspect",
	}

	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg := agent.RunConfig{
				Model:           "flaky",
				CheckpointModel: "p1/flaky",
				MaxTurns:        3,
				Tools:           []agent.Tool{probeTool{name: "inspect", gate: toolGate}},
			}
			_, errs[idx] = runAgent(ctx, streamer, cfg, []llm.Part{{Kind: llm.PartText, Text: "go"}})
		}(i)
	}

	// Wait for the single probe turn to enter Stream; siblings must stay blocked!
	<-streamer.turn1Start
	time.Sleep(40 * time.Millisecond)
	if got := streamer.maxInFlight.Load(); got != 1 {
		t.Fatalf("same-attempt fanout burst during half-open probe: maxInFlight=%d, want 1", got)
	}
	if got := streamer.calls.Load(); got != 1 {
		t.Fatalf("calls started while probe in flight = %d, want 1", got)
	}

	// Release Turn 1 (valid tool call). Validation must fire BEFORE tool finishes
	// and immediately unblock the other 3 siblings concurrently!
	close(streamer.turn1Go)
	select {
	case <-validatedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("valid tool-call turn did not trigger RecordValidatedTurn")
	}

	// All 3 siblings should now enter Stream concurrently while Turn 1's tool is still blocked!
	for i := range workers - 1 {
		select {
		case <-streamer.postEnter:
		case <-time.After(3 * time.Second):
			t.Fatalf("sibling %d did not unblock after validated tool turn", i+1)
		}
	}
	if got := streamer.maxInFlight.Load(); got < 2 {
		t.Fatalf("expected siblings to fan out concurrently after validation, maxInFlight=%d", got)
	}

	close(streamer.postRelease)
	close(toolGate)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
}

func TestTruncatedEmptyAndProtocolInvalidResponsesDoNotValidateHalfOpenProbe(t *testing.T) {
	cases := []struct {
		name      string
		responses [][]llm.Event
		finish    func(string) (json.RawMessage, error)
		tools     []agent.Tool
		wantValid bool
	}{
		{
			name: "truncated_then_valid",
			responses: [][]llm.Event{
				{
					{Kind: llm.EventTextDelta, Text: `{"partial":`},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 5}},
					{Kind: llm.EventDone, StopReason: "max_tokens"},
				},
				terminalEvents("", `{"ok":true}`),
			},
			wantValid: true,
		},
		{
			name: "empty_text_only",
			responses: [][]llm.Event{
				{
					{Kind: llm.EventTextDelta, Text: "   "},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 1}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
				{
					{Kind: llm.EventTextDelta, Text: ""},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 1}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
				{
					{Kind: llm.EventTextDelta, Text: "   "},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 1}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
			wantValid: false,
		},
		{
			name: "invalid_json_schema_only",
			responses: [][]llm.Event{
				terminalEvents("", "not json"),
				terminalEvents("", "still not json"),
				terminalEvents("", "bad json"),
			},
			finish: func(s string) (json.RawMessage, error) {
				if !json.Valid([]byte(s)) {
					return nil, errors.New("invalid json")
				}
				return json.RawMessage(s), nil
			},
			wantValid: false,
		},
		{
			name: "protocol_invalid_tool_call_unknown_tool",
			responses: [][]llm.Event{
				{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "c1", Name: "nonexistent_tool"}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, Args: `{}`}},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 5}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				},
				{
					{Kind: llm.EventTextDelta, Text: "   "},
					{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 1}},
					{Kind: llm.EventDone, StopReason: "stop"},
				},
			},
			tools:     []agent.Tool{probeTool{name: "inspect"}},
			wantValid: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := newFakeProbeController()
			ctrl.setHalfOpen("p1/flaky", 2)
			ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-1"))
			gate := EndpointProbeFromContext(ctx)
			gate.Admit("p1/flaky")

			var turnNum atomic.Int32
			var validatedOnTurn atomic.Int32
			ctrl.onValidated = func(string, uint64) {
				validatedOnTurn.Store(turnNum.Load())
			}

			seq := &sequenceStreamer{responses: tc.responses}
			counting := streamerFunc(func(sctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
				turnNum.Add(1)
				return seq.Stream(sctx, req)
			})
			cfg := agent.RunConfig{
				Model:           "flaky",
				CheckpointModel: "p1/flaky",
				MaxTurns:        2,
				Finish:          tc.finish,
				Tools:           tc.tools,
			}
			_, _ = runAgent(ctx, counting, cfg, []llm.Part{{Kind: llm.PartText, Text: "go"}})

			ctrl.mu.Lock()
			stillHalfOpen := ctrl.endpoints["p1/flaky"].halfOpen
			valCount := len(ctrl.validatedCalls)
			ctrl.mu.Unlock()

			if tc.wantValid {
				if valCount != 1 || stillHalfOpen {
					t.Fatalf("expected validation after recovery turn, valCount=%d stillHalfOpen=%v", valCount, stillHalfOpen)
				}
				if got := validatedOnTurn.Load(); got != 2 {
					t.Fatalf("truncated turn 1 must not validate; validated on turn %d, want 2", got)
				}
			} else {
				if valCount != 0 || !stillHalfOpen {
					t.Fatalf("unusable response must NOT validate half-open probe: valCount=%d stillHalfOpen=%v", valCount, stillHalfOpen)
				}
			}
		})
	}
}

type streamerFunc func(context.Context, llm.Request) iter.Seq2[llm.Event, error]

func (f streamerFunc) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return f(ctx, req)
}

func TestOverflowSpillAdmitsProbeAtomicallyAndFallsBackWhenClaimedByPeer(t *testing.T) {
	t.Run("skips overflow claimed by another attempt and falls back to home", func(t *testing.T) {
		ctrl := newFakeProbeController()
		ctrl.setClaimedByOther("p2/overflow", "other-att", 4)
		ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-1"))
		gate := EndpointProbeFromContext(ctx)
		gate.Admit("p1/home")

		pool := NewWorkerPool(3)
		pool.SetPolicy(3, nil, func(ep string) int {
			if ep == "p1/home" {
				return 1
			}
			return 2
		})
		opts := Options{
			EndpointModel: "p1/home",
			Model:         "home",
			Pool:          pool,
			Overflow:      []Endpoint{{Name: "p2/overflow", Model: "overflow"}},
		}

		// Occupy p1/home briefly so WorkerPool first offers p2/overflow to worker 2.
		s1, err := acquireAgentSlot(ctx, opts, nil, "d1", priorityFanout, true)
		if err != nil || s1.Name != "p1/home" {
			t.Fatalf("s1 = %+v, err=%v", s1, err)
		}
		done := make(chan agentSlot, 1)
		errCh := make(chan error, 1)
		go func() {
			s2, err := acquireAgentSlot(ctx, opts, nil, "d2", priorityFanout, true)
			if err != nil {
				errCh <- err
				return
			}
			done <- s2
		}()
		// Give s2 a moment to try p2/overflow (which must be rejected) and queue for p1/home.
		time.Sleep(30 * time.Millisecond)
		s1.release()
		select {
		case err := <-errCh:
			t.Fatalf("s2 error: %v", err)
		case s2 := <-done:
			defer s2.release()
			if s2.Name != "p1/home" || s2.spilled {
				t.Fatalf("s2 should fall back to p1/home when p2/overflow is claimed by another attempt, got %+v", s2)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("s2 timed out waiting for home slot after overflow denial")
		}
	})

	t.Run("reopened live breaker stops all waiting siblings without second probe request", func(t *testing.T) {
		ctrl := newFakeProbeController()
		ctrl.setHalfOpen("p1/flaky", 5)
		ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-1"))
		gate := EndpointProbeFromContext(ctx)
		gate.Admit("p1/flaky")

		rel1, err := gate.AcquireTurn(ctx, "p1/flaky")
		if err != nil {
			t.Fatalf("worker 1 AcquireTurn: %v", err)
		}
		const waiters = 4
		errCh := make(chan error, waiters)
		for range waiters {
			go func() {
				_, werr := gate.AcquireTurn(ctx, "p1/flaky")
				errCh <- werr
			}()
		}
		time.Sleep(30 * time.Millisecond)

		// Simulate live 429/quota re-opening the breaker before worker 1 releases unvalidated.
		ctrl.setOpen("p1/flaky", 6)
		rel1(false)

		for i := range waiters {
			select {
			case err := <-errCh:
				if !errors.Is(err, ErrEndpointProbeBlocked) {
					t.Fatalf("waiting sibling %d error = %v, want ErrEndpointProbeBlocked", i+1, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("waiting sibling %d did not wake after breaker reopened", i+1)
			}
		}
	})

	t.Run("multiple spilled workers on half-open overflow serialize until first validated turn", func(t *testing.T) {
		ctrl := newFakeProbeController()
		ctrl.setHalfOpen("p2/overflow", 7)
		validatedCh := make(chan struct{}, 1)
		ctrl.onValidated = func(endpoint string, _ uint64) {
			if endpoint == "p2/overflow" {
				select {
				case validatedCh <- struct{}{}:
				default:
				}
			}
		}

		ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-spill"))
		gate := EndpointProbeFromContext(ctx)
		gate.Admit("p1/home")

		pool := NewWorkerPool(5)
		pool.SetPolicy(5, nil, func(ep string) int {
			if ep == "p1/home" {
				return 1
			}
			return 4
		})
		overflowStreamer := &burstCheckingStreamer{
			turn1Start:  make(chan struct{}),
			turn1Go:     make(chan struct{}),
			postEnter:   make(chan struct{}, 8),
			postRelease: make(chan struct{}),
		}
		opts := Options{
			EndpointModel: "p1/home",
			Model:         "home",
			Pool:          pool,
			Overflow:      []Endpoint{{Name: "p2/overflow", Client: overflowStreamer, Model: "overflow"}},
		}

		// Occupy p1/home so the 3 additional workers spill concurrently onto p2/overflow.
		homeSlot, err := acquireAgentSlot(ctx, opts, nil, "home-holder", priorityFanout, false)
		if err != nil {
			t.Fatalf("acquire home slot: %v", err)
		}
		defer homeSlot.release()

		const spillWorkers = 3
		var wg sync.WaitGroup
		errs := make([]error, spillWorkers)
		for i := range spillWorkers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				slot, serr := acquireAgentSlot(ctx, opts, nil, "spill", priorityFanout, true)
				if serr != nil {
					errs[idx] = serr
					return
				}
				defer slot.release()
				if slot.Name != "p2/overflow" || !slot.spilled {
					errs[idx] = errors.New("expected spill onto p2/overflow")
					return
				}
				_, errs[idx] = runAgent(ctx, slot.Client, agent.RunConfig{
					Model:           slot.Model,
					CheckpointModel: slot.Name,
					MaxTurns:        2,
				}, []llm.Part{{Kind: llm.PartText, Text: "review"}})
			}(i)
		}

		<-overflowStreamer.turn1Start
		time.Sleep(40 * time.Millisecond)
		if got := overflowStreamer.maxInFlight.Load(); got != 1 {
			t.Fatalf("spilled overflow burst while half-open: maxInFlight=%d, want 1", got)
		}

		close(overflowStreamer.turn1Go)
		select {
		case <-validatedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("first validated overflow turn did not trigger recovery")
		}
		for i := range spillWorkers - 1 {
			select {
			case <-overflowStreamer.postEnter:
			case <-time.After(3 * time.Second):
				t.Fatalf("spilled sibling %d did not unblock after overflow validation", i+1)
			}
		}
		close(overflowStreamer.postRelease)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("spill worker %d failed: %v", i, err)
			}
		}
	})

	t.Run("generation bump during in-flight probe wakes waiters without deadlock", func(t *testing.T) {
		ctrl := newFakeProbeController()
		ctrl.setHalfOpen("p1/flaky", 5)
		ctx := WithEndpointProbe(t.Context(), ctrl.forAttempt("att-1"))
		gate := EndpointProbeFromContext(ctx)
		if adm := gate.Admit("p1/flaky"); !adm.Allowed || !adm.Probing {
			t.Fatalf("initial Admit = %+v", adm)
		}

		// Worker 1 acquires the single in-flight probe slot at generation 5.
		rel1, err := gate.AcquireTurn(ctx, "p1/flaky")
		if err != nil {
			t.Fatalf("worker 1 AcquireTurn: %v", err)
		}

		// Worker 2 blocks waiting on <-waitCh.
		w2Ready := make(chan func(bool), 1)
		w2Err := make(chan error, 1)
		go func() {
			rel, err := gate.AcquireTurn(ctx, "p1/flaky")
			if err != nil {
				w2Err <- err
				return
			}
			w2Ready <- rel
		}()
		time.Sleep(25 * time.Millisecond)

		// While Worker 1 is in flight, a sub-threshold failure bumps generation
		// (5 -> 6) without clearing probeID/probeGen, and a concurrent spill calls
		// gate.Admit("p1/flaky"), updating st.generation to 6 while st.inFlight is true.
		ctrl.mu.Lock()
		ctrl.endpoints["p1/flaky"].gen = 6
		ctrl.mu.Unlock()
		if adm2 := gate.Admit("p1/flaky"); !adm2.Allowed || !adm2.Probing || adm2.Generation != 6 || adm2.LeaseGeneration != 5 {
			t.Fatalf("concurrent Admit after sub-threshold bump = %+v", adm2)
		}

		// Worker 1 finishes its turn (stale gen 5): must NOT clear probing for gen 6,
		// MUST clear st.inFlight and close waitCh so Worker 2 wakes with no deadlock!
		rel1(true)

		select {
		case err := <-w2Err:
			t.Fatalf("worker 2 failed: %v", err)
		case rel2 := <-w2Ready:
			// Worker 2 now runs at generation 6 and validates recovery cleanly.
			ctrl.mu.Lock()
			stillHalfOpen := ctrl.endpoints["p1/flaky"].halfOpen
			ctrl.mu.Unlock()
			if !stillHalfOpen {
				t.Fatal("stale gen-5 turn must not have cleared gen-6 halfOpen")
			}
			rel2(true)
			ctrl.mu.Lock()
			cleared := !ctrl.endpoints["p1/flaky"].halfOpen
			ctrl.mu.Unlock()
			if !cleared {
				t.Fatal("gen-6 validated turn did not clear halfOpen")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("deadlock: worker 2 did not wake after generation bump during in-flight probe")
		}
	})
}
