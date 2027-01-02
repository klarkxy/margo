package review

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestPrefillGateBoundsConcurrencyAndIdempotentRelease(t *testing.T) {
	gate := newPrefillGate(2)
	rel1, err := gate.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	rel2, err := gate.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if got := gate.InUse(); got != 2 {
		t.Fatalf("InUse = %d, want 2", got)
	}

	acquired3 := make(chan func(), 1)
	go func() {
		rel, err := gate.Acquire(t.Context(), nil)
		if err == nil {
			acquired3 <- rel
		}
	}()

	select {
	case <-acquired3:
		t.Fatal("third prefiller acquired permit while cap=2 was full")
	case <-time.After(30 * time.Millisecond):
	}

	// Double release must be idempotent and only free one permit.
	rel1()
	rel1()

	var rel3 func()
	select {
	case rel3 = <-acquired3:
	case <-time.After(time.Second):
		t.Fatal("third prefiller did not wake after release")
	}
	if got := gate.InUse(); got != 2 {
		t.Fatalf("InUse = %d after handoff, want 2", got)
	}

	rel2()
	rel3()
	if got := gate.InUse(); got != 0 {
		t.Fatalf("InUse = %d after all releases, want 0", got)
	}
}

func TestPrefillGateContextCancelAbortAndPanicSafety(t *testing.T) {
	gate := newPrefillGate(1)
	rel1, err := gate.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}

	// Context cancellation returns error without leaking or taking a permit.
	cancelCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := gate.Acquire(cancelCtx, nil); err == nil {
		t.Fatal("expected canceled Acquire to fail")
	}

	// Closing abortCh wakes waiter without holding a permit.
	abortCh := make(chan struct{})
	aborted := make(chan error, 1)
	go func() {
		rel, err := gate.Acquire(t.Context(), abortCh)
		rel()
		aborted <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(abortCh)
	select {
	case err := <-aborted:
		if err != nil {
			t.Fatalf("aborted Acquire returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not wake when abortCh closed")
	}
	if got := gate.InUse(); got != 1 {
		t.Fatalf("InUse = %d, want 1", got)
	}
	rel1()

	// Panic while holding permit releases cleanly via defer.
	func() {
		defer func() { _ = recover() }()
		rel, err := gate.Acquire(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rel()
		panic("simulated prefill panic")
	}()
	if got := gate.InUse(); got != 0 {
		t.Fatalf("InUse = %d after panic defer, want 0", got)
	}
}

func TestPrefillGateQueuesOutsideWorkerPool(t *testing.T) {
	gate := newPrefillGate(2)
	pool := NewWorkerPool(4)

	var activeSlots []func()
	var activePrefills []func()
	for range 2 {
		relP, err := gate.Acquire(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		activePrefills = append(activePrefills, relP)
		_, relS, err := acquireWorkerSlot(t.Context(), pool, slotRequest{home: "home"})
		if err != nil {
			t.Fatal(err)
		}
		activeSlots = append(activeSlots, relS)
	}

	// Three additional workers queue in prefillGate BEFORE acquiring WorkerPool slots.
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			relP, err := gate.Acquire(t.Context(), nil)
			if err != nil {
				return
			}
			defer relP()
			_, relS, err := acquireWorkerSlot(t.Context(), pool, slotRequest{home: "home"})
			if err != nil {
				return
			}
			defer relS()
		}()
	}

	time.Sleep(30 * time.Millisecond)
	if got := pool.InUse(); got != 2 {
		t.Fatalf("pool.InUse() = %d while 3 waiters queue in prefillGate, want 2", got)
	}

	// Independent callers can immediately use the remaining 2 free WorkerPool slots.
	_, relInd1, err := acquireWorkerSlot(t.Context(), pool, slotRequest{home: "other"})
	if err != nil {
		t.Fatalf("independent slot 1 blocked: %v", err)
	}
	_, relInd2, err := acquireWorkerSlot(t.Context(), pool, slotRequest{home: "other"})
	if err != nil {
		t.Fatalf("independent slot 2 blocked: %v", err)
	}
	relInd1()
	relInd2()

	for _, rel := range activePrefills {
		rel()
	}
	for _, rel := range activeSlots {
		rel()
	}
	wg.Wait()
	if got := gate.InUse(); got != 0 || pool.InUse() != 0 {
		t.Fatalf("leaked resources: prefill.InUse=%d pool.InUse=%d", gate.InUse(), pool.InUse())
	}
}

func largePrefillTestInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	input := surveyTestInput(t)
	// Add enough diff lines (~80KB -> ~20k estimated tokens > 16k threshold)
	// so reviewer prompts reliably exceed defaultLargePrefillMinTokens.
	lineText := strings.Repeat("const payloadSegmentForLargePrefillTest = 1234567890 // ", 4)
	lines := make([]diff.Line, 0, 360)
	for i := 1; i <= 360; i++ {
		lines = append(lines, diff.Line{
			Kind:     diff.LineAdded,
			Text:     fmt.Sprintf("%s line %d", lineText, i),
			HeadLine: i,
		})
	}
	input.Diff.Files = append(input.Diff.Files, &diff.File{
		Path:   "large.go",
		Status: diff.StatusModified,
		Added:  len(lines),
		Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: len(lines), Lines: lines}},
	})
	return input
}

type progressivePrefillStreamer struct {
	planDirs         int
	coldPlanner      bool
	failFirstN       int
	hardFailFirst    bool
	prefillStarted   chan int
	allowFirstDelta  chan struct{}
	finishGeneration chan struct{}

	mu             sync.Mutex
	activePrefills int
	maxPrefills    int
	activeGen      int
	maxGen         int
	reviewerSeq    int
	recheckStarted atomic.Bool
}

func (s *progressivePrefillStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	return func(yield func(llm.Event, error) bool) {
		switch {
		case strings.Contains(text, "plan the review"):
			var b strings.Builder
			b.WriteString(`{"directions":[`)
			for i := 1; i <= s.planDirs; i++ {
				if i > 1 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"name":"dir-%d","focus":"focus-%d","questions":["q%d?"]}`, i, i, i)
			}
			b.WriteString(`]}`)
			events := terminalEvents("", b.String())
			if s.coldPlanner {
				// Cold planner (0% cache hit) keeps launchGate != nil.
				events[1].Usage.UncachedInput = 25000
				events[1].Usage.CacheRead = 0
			} else {
				// High warm cache hit (>=80%) on 1 turn triggers the gate == nil bypass!
				events[1].Usage.UncachedInput = 100
				events[1].Usage.CacheRead = 25000
			}
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}

		case strings.Contains(text, "rechecker"):
			s.recheckStarted.Store(true)
			events := terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`)
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}

		case strings.Contains(text, "review direction"):
			s.mu.Lock()
			s.reviewerSeq++
			seq := s.reviewerSeq
			s.activePrefills++
			if s.activePrefills > s.maxPrefills {
				s.maxPrefills = s.activePrefills
			}
			s.mu.Unlock()

			prefillLeft := false
			leavePrefill := func() {
				if !prefillLeft {
					prefillLeft = true
					s.mu.Lock()
					s.activePrefills--
					s.mu.Unlock()
				}
			}
			defer leavePrefill()

			if s.prefillStarted != nil {
				select {
				case s.prefillStarted <- seq:
				case <-ctx.Done():
					yield(llm.Event{}, ctx.Err())
					return
				}
			}

			if s.hardFailFirst && seq == 1 {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 402, Body: `{"error":{"type":"insufficient_quota","message":"credits_exhausted"}}`})
				return
			}
			if s.failFirstN > 0 && seq <= s.failFirstN {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 400, Body: `{"error":{"type":"invalid_request_error","message":"bad direction prompt"}}`})
				return
			}

			if s.allowFirstDelta != nil {
				select {
				case <-s.allowFirstDelta:
				case <-ctx.Done():
					yield(llm.Event{}, ctx.Err())
					return
				}
			}

			// Emit meaningful first stream delta (releases prefillGate permit!).
			if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `{"findings":[`}, nil) {
				return
			}
			leavePrefill()

			s.mu.Lock()
			s.activeGen++
			if s.activeGen > s.maxGen {
				s.maxGen = s.activeGen
			}
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				s.activeGen--
				s.mu.Unlock()
			}()

			if s.finishGeneration != nil {
				select {
				case <-s.finishGeneration:
				case <-ctx.Done():
					yield(llm.Event{}, ctx.Err())
					return
				}
			}
			if !yield(llm.Event{Kind: llm.EventTextDelta, Text: `]}`}, nil) {
				return
			}
			if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 500, CacheRead: 25000, Output: 10}}, nil) {
				return
			}
			yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)

		default:
			events := terminalEvents("", "survey summary")
			events[1].Usage.UncachedInput = 25000
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestWarmPlannerVerbatimBypassesPrefillGateOnSmallUncachedDelta(t *testing.T) {
	pool := NewWorkerPool(5)
	st := &progressivePrefillStreamer{
		planDirs:         5,
		prefillStarted:   make(chan int, 5),
		allowFirstDelta:  make(chan struct{}),
		finishGeneration: make(chan struct{}),
	}
	input := largePrefillTestInput(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{
			Input:       input,
			Client:      st,
			Model:       "fake",
			Effort:      "high",
			Plan:        "survey",
			Intensity:   store.IntensityHeavy,
			Concurrency: 5,
			Pool:        pool,
		})
		done <- err
	}()

	// All 5 reviewers share the warm verbatim L0+L1+L2+Survey prefix; their
	// uncached delta is only the small direction task (<16k), so all 5 must
	// launch concurrently without serializing into waves of 2.
	for i := 0; i < 5; i++ {
		select {
		case <-st.prefillStarted:
		case err := <-done:
			t.Fatalf("review exited early: %v", err)
		case <-ctx.Done():
			close(st.allowFirstDelta)
			close(st.finishGeneration)
			if runErr := <-done; runErr != nil {
				t.Logf("run exited with %v", runErr)
			}
			t.Fatalf("only %d/5 warm-verbatim reviewers started concurrently; cached prefix should not trigger prefillGate", i)
		}
	}
	close(st.allowFirstDelta)
	close(st.finishGeneration)
	if err := <-done; err != nil {
		t.Fatalf("Run failed: %v", err)
	}
}

func TestWarmPlannerLargeUncachedDeltaBoundedToTwoAndDecoupledFromGeneration(t *testing.T) {
	pool := NewWorkerPool(5)
	// Make each direction's focus large (>64KB -> >16k uncached delta tokens)
	// so even with a warm verbatim Planner, prefillGate engages on the large
	// uncached delta while keeping generation decoupled from the 2-prefill cap.
	bigFocus := strings.Repeat("uncached direction prompt delta payload ", 1700)
	st := &progressivePrefillStreamer{
		planDirs:         5,
		prefillStarted:   make(chan int, 5),
		allowFirstDelta:  make(chan struct{}, 5),
		finishGeneration: make(chan struct{}),
	}
	var dirPlan strings.Builder
	dirPlan.WriteString(`{"directions":[`)
	for i := 1; i <= 5; i++ {
		if i > 1 {
			dirPlan.WriteByte(',')
		}
		fmt.Fprintf(&dirPlan, `{"name":"dir-%d","focus":"%s %d","questions":["q%d?"]}`, i, bigFocus, i, i)
	}
	dirPlan.WriteString(`]}`)
	wrapped := &customPlanPrefillStreamer{progressivePrefillStreamer: st, planJSON: dirPlan.String()}
	input := surveyTestInput(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{
			Input:       input,
			Client:      wrapped,
			Model:       "fake",
			Effort:      "high",
			Plan:        "survey",
			Intensity:   store.IntensityHeavy,
			Concurrency: 5,
			Pool:        pool,
		})
		done <- err
	}()

	// Exactly 2 reviewers must enter prefill initially because each direction's
	// uncached delta exceeds defaultLargePrefillMinTokens.
	for range 2 {
		select {
		case <-st.prefillStarted:
		case err := <-done:
			t.Fatalf("review exited early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial 2 prefillers")
		}
	}
	select {
	case seq := <-st.prefillStarted:
		t.Fatalf("reviewer %d entered prefill while 2 large uncached prefills were already active", seq)
	case <-time.After(50 * time.Millisecond):
	}

	if got := pool.InUse(); got != 2 {
		t.Fatalf("pool.InUse() = %d while 3 reviewers queue for prefill, want 2", got)
	}
	_, relInd, err := acquireWorkerSlot(ctx, pool, slotRequest{home: "independent"})
	if err != nil {
		t.Fatalf("independent caller blocked by prefill waiters: %v", err)
	}
	relInd()

	for i := 0; i < 3; i++ {
		st.allowFirstDelta <- struct{}{}
		select {
		case <-st.prefillStarted:
		case err := <-done:
			t.Fatalf("review exited early on wave %d: %v", i, err)
		case <-ctx.Done():
			t.Fatalf("queued reviewer did not enter prefill after earlier reviewer streamed (wave %d)", i)
		}
	}
	st.allowFirstDelta <- struct{}{}
	st.allowFirstDelta <- struct{}{}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		mg := st.maxGen
		st.mu.Unlock()
		if mg == 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(st.finishGeneration)

	if err := <-done; err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	st.mu.Lock()
	maxP, maxG := st.maxPrefills, st.maxGen
	st.mu.Unlock()
	if maxP != 2 {
		t.Fatalf("maxPrefills = %d, want 2", maxP)
	}
	if maxG < 4 {
		t.Fatalf("maxGen = %d, expected generation concurrency decoupled from 2-prefill cap (>=4)", maxG)
	}
}

type customPlanPrefillStreamer struct {
	*progressivePrefillStreamer
	planJSON string
}

func (s *customPlanPrefillStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	if strings.Contains(text, "plan the review") {
		return func(yield func(llm.Event, error) bool) {
			events := terminalEvents("", s.planJSON)
			events[1].Usage.UncachedInput = 100
			events[1].Usage.CacheRead = 25000
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
	return s.progressivePrefillStreamer.Stream(ctx, req)
}

func TestLargePrefillErrorsReleasePermitsWithoutDeadlock(t *testing.T) {
	st := &progressivePrefillStreamer{
		planDirs:    4,
		coldPlanner: true,
		failFirstN:  2, // First 2 reviewers fail with HTTP 400 before emitting any stream event.
	}
	input := largePrefillTestInput(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res, _ := Run(ctx, Options{
		Input:       input,
		Client:      st,
		Model:       "fake",
		Plan:        "survey",
		Intensity:   store.IntensityHeavy,
		Concurrency: 4,
	})
	if len(res.IncompleteDirections) != 2 {
		t.Fatalf("IncompleteDirections = %v, want 2 failed + 2 succeeded", res.IncompleteDirections)
	}
	succeeded := 0
	for _, a := range res.Agents {
		if a.Kind == "reviewer" && !a.Failed {
			succeeded++
		}
	}
	if succeeded != 2 {
		t.Fatalf("succeeded reviewers = %d, want 2 (permits from failed prefillers must be released)", succeeded)
	}
	st.mu.Lock()
	maxP := st.maxPrefills
	st.mu.Unlock()
	if maxP > 2 {
		t.Fatalf("maxPrefills = %d, want <= 2", maxP)
	}
}

func TestColdPlannerGateAndPrefillGateProgressiveFanout(t *testing.T) {
	pool := NewWorkerPool(5)
	st := &progressivePrefillStreamer{
		planDirs:         5,
		coldPlanner:      true,
		prefillStarted:   make(chan int, 5),
		allowFirstDelta:  make(chan struct{}, 5),
		finishGeneration: make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{
			Input:       largePrefillTestInput(t),
			Client:      st,
			Model:       "fake",
			Plan:        "survey",
			Intensity:   store.IntensityHeavy,
			Concurrency: 5,
			Pool:        pool,
		})
		done <- err
	}()

	// With cold Planner (gate != nil), only the launchGate leader starts first.
	select {
	case <-st.prefillStarted:
	case err := <-done:
		t.Fatalf("review exited early: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for leader prefill")
	}
	select {
	case seq := <-st.prefillStarted:
		t.Fatalf("sibling %d bypassed launchGate before leader emitted first delta", seq)
	case <-time.After(40 * time.Millisecond):
	}

	// Leader emits first delta -> opens launchGate AND releases its prefill permit!
	// Now exactly 2 of the remaining 4 siblings enter prefill concurrently (bounded by prefillGate cap=2).
	st.allowFirstDelta <- struct{}{}
	for range 2 {
		select {
		case <-st.prefillStarted:
		case err := <-done:
			t.Fatalf("review exited early after leader delta: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for 2 siblings after launchGate opened")
		}
	}
	select {
	case seq := <-st.prefillStarted:
		t.Fatalf("sibling %d exceeded prefillGate cap=2 after launchGate opened", seq)
	case <-time.After(40 * time.Millisecond):
	}
	// Leader is generating (1 slot) + 2 siblings are prefilling (2 slots) -> 3/5 pool slots used.
	if got := pool.InUse(); got != 3 {
		t.Fatalf("pool.InUse() = %d, want 3 (1 generating + 2 prefilling, 2 queued outside pool)", got)
	}

	// Release remaining 4 siblings progressively.
	for range 4 {
		st.allowFirstDelta <- struct{}{}
	}
	close(st.finishGeneration)
	if err := <-done; err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	st.mu.Lock()
	maxP := st.maxPrefills
	st.mu.Unlock()
	if maxP != 2 {
		t.Fatalf("maxPrefills = %d, want 2", maxP)
	}
}

func TestSmallPrefillBypassesPrefillGate(t *testing.T) {
	st := &progressivePrefillStreamer{
		planDirs:        4,
		prefillStarted:  make(chan int, 4),
		allowFirstDelta: make(chan struct{}),
	}
	input := surveyTestInput(t) // Small prompt (<16k tokens) must bypass prefillGate.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Options{
			Input:       input,
			Client:      st,
			Model:       "fake",
			Plan:        "survey",
			Intensity:   store.IntensityHeavy,
			Concurrency: 4,
		})
		done <- err
	}()

	// All 4 small-prefill reviewers must enter simultaneously without blocking at cap=2.
	for i := 0; i < 4; i++ {
		select {
		case <-st.prefillStarted:
		case err := <-done:
			t.Fatalf("review exited early: %v", err)
		case <-ctx.Done():
			close(st.allowFirstDelta)
			<-done
			t.Fatalf("only %d/4 small-prefill reviewers started concurrently; expected zero-overhead bypass", i)
		}
	}
	close(st.allowFirstDelta)
	if err := <-done; err != nil {
		t.Fatalf("Run failed: %v", err)
	}
}

func TestLargePrefillWithRecheckAndPassTrackerNoDeadlock(t *testing.T) {
	// 1) Recheck running alongside 4 large direction reviewers must not deadlock.
	st := &progressivePrefillStreamer{
		planDirs: 4,
	}
	input := largePrefillTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := Run(ctx, Options{
		Input:       input,
		Client:      st,
		Model:       "fake",
		Plan:        "survey",
		Intensity:   store.IntensityHeavy,
		Concurrency: 4,
	})
	if err != nil {
		t.Fatalf("Run with recheck failed: %v", err)
	}
	if !st.recheckStarted.Load() || len(res.Rechecks) != 1 || res.Rechecks[0].Status != "resolved" {
		t.Fatalf("expected recheck to complete cleanly alongside prefillGate, got %+v", res.Rechecks)
	}

	// 2) passTracker hard trip while reviewers wait in prefillGate must wake and abort promptly.
	tripSt := &progressivePrefillStreamer{
		planDirs:       4,
		hardFailFirst:  true,
		prefillStarted: make(chan int, 4),
	}
	tripCtx, tripCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer tripCancel()
	_, err = Run(tripCtx, Options{
		Input:       largePrefillTestInput(t),
		Client:      tripSt,
		Model:       "fake",
		Plan:        "survey",
		Intensity:   store.IntensityHeavy,
		Concurrency: 4,
	})
	if err == nil {
		t.Fatal("expected passTracker hard failure to fail review")
	}
}
