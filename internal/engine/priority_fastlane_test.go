package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestDirectLocalManualUsesExpressSlotWhenBackgroundFull(t *testing.T) {
	for _, via := range []string{"cli", "tray", "api"} {
		t.Run(via, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Concurrency = 2
			h.cfg.Watch.Debounce = "1ms"
			h.watcher.results = []watch.Result{
				pullResult("o/r1", "o", "r1", openPull(1, "me", "h1"), openPull(2, "me", "h2"), openPull(3, "me", "h3")),
			}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(2 * time.Millisecond)

			bg1 := h.awaitStarted()
			bg2 := h.awaitStarted()
			if bg1.Priority || bg2.Priority {
				t.Fatalf("watch attempts marked priority: %+v %+v", bg1, bg2)
			}
			// Third watch PR stays queued because Concurrency=2 is full.
			h.expectNoStart()

			// Direct local manual task starts immediately via the +1 express slot
			// without canceling running background attempts.
			m1Key := state.NewPRKey("o", "manual1", 10)
			m1ID, err := h.engine.Request(h.ctx, m1Key, state.ReviewParams{}, via)
			if err != nil {
				t.Fatal(err)
			}
			m1 := h.awaitStarted()
			if m1.PR != m1Key || m1.Trigger != policy.TriggerManual || !m1.Priority || m1ID != m1.ID {
				t.Fatalf("first manual = %+v (returned id %q)", m1, m1ID)
			}
			if snap := h.engine.Snapshot(); snap.Running != 3 || snap.Concurrency != 2 {
				t.Fatalf("running/concurrency = %d/%d, want 3/2", snap.Running, snap.Concurrency)
			}

			// A second direct manual task waits while the single express slot is busy.
			m2Key := state.NewPRKey("o", "manual2", 11)
			m2ID, err := h.engine.Request(h.ctx, m2Key, state.ReviewParams{}, via)
			if err != nil {
				t.Fatal(err)
			}
			if m2ID != "" {
				t.Fatalf("second manual started beyond +1 express cap: %q", m2ID)
			}
			h.expectNoStart()

			// Finishing m1 immediately hands the express slot to m2 while bg1/bg2 keep running.
			h.finishAndWait(m1.ID, successResult("m1"))
			m2 := h.awaitStarted()
			if m2.PR != m2Key || !m2.Priority {
				t.Fatalf("second manual = %+v", m2)
			}

			// Finishing both background tasks leaves only m2 (1/2). A third manual task
			// takes the second normal slot, and a fourth must wait (no express slot when bgRunning==0).
			h.finishAndWait(bg1.ID, successResult(bg1.Head))
			// Watch PR #3 could take the freed normal slot if no manual was ahead; finish bg2 first after queuing m3 & m4.
			m3Key := state.NewPRKey("o", "manual3", 12)
			if _, err := h.engine.Request(h.ctx, m3Key, state.ReviewParams{}, via); err != nil {
				t.Fatal(err)
			}
			m3 := h.awaitStarted()
			if m3.PR != m3Key || !m3.Priority {
				t.Fatalf("third manual = %+v", m3)
			}
			h.finishAndWait(bg2.ID, successResult(bg2.Head))
			// Now m2 and m3 occupy 2/2 slots and bgRunning==0; m4 must NOT over-subscribe.
			m4Key := state.NewPRKey("o", "manual4", 13)
			if _, err := h.engine.Request(h.ctx, m4Key, state.ReviewParams{}, via); err != nil {
				t.Fatal(err)
			}
			h.expectNoStart()

			h.finishAndWait(m2.ID, successResult("m2"))
			m4 := h.awaitStarted()
			if m4.PR != m4Key || !m4.Priority {
				t.Fatalf("fourth manual = %+v", m4)
			}
			h.finishAndWait(m3.ID, successResult("m3"))
			h.finishAndWait(m4.ID, successResult("m4"))
			// Finally queued background PR #3 runs on normal capacity.
			bg3 := h.awaitStarted()
			if bg3.PR != state.NewPRKey("o", "r1", 3) || bg3.Priority {
				t.Fatalf("remaining watch = %+v", bg3)
			}
			h.finishAndWait(bg3.ID, successResult("h3"))
		})
	}
}

func TestDirectLocalManualFIFOAndExcludesBatchRetries(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/bg", "o", "bg", openPull(1, "me", "h1"), openPull(2, "me", "h2")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Let bg#1 occupy the single normal slot, then fail bg#2 so RegisterRetries ("batch") can target it.
	bg1 := h.awaitStarted()
	h.finishAndWait(bg1.ID, successResult("h1"))
	bg2 := h.awaitStarted()
	h.finishAndWait(bg2.ID, ExecResult{Err: fmt.Errorf("%w: terminal", runner.ErrRefused)})

	// Put a fresh background watch PR on the single normal slot.
	bg3Key := state.NewPRKey("o", "bg", 3)
	if err := h.injectOpenPull(bg3Key, openPull(3, "me", "h3")); err != nil {
		t.Fatal(err)
	}
	h.advance(2 * time.Millisecond)
	bg3 := h.awaitStarted()

	// Legacy RegisterRetries (via="batch") is NOT direct local manual and must NOT take the express slot.
	n, err := h.engine.RegisterRetries(h.ctx, []RetryIntent{{Key: state.NewPRKey("o", "bg", 2), Head: "h2", AttemptID: bg2.ID}})
	if err != nil || n != 1 {
		t.Fatalf("RegisterRetries = (%d, %v)", n, err)
	}
	h.expectNoStart()

	// Submit direct manual requests out of alphabetical repo order while express slot is filled by a first one.
	firstManual := state.NewPRKey("o", "m0", 1)
	if _, err := h.engine.Request(h.ctx, firstManual, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	m0 := h.awaitStarted()
	if m0.PR != firstManual || !m0.Priority {
		t.Fatalf("m0 = %+v", m0)
	}
	// Queue z before a with distinct timestamps; FIFO must run z before a, and both before legacy batch.
	zKey := state.NewPRKey("o", "zrepo", 1)
	aKey := state.NewPRKey("o", "arepo", 1)
	if _, err := h.engine.Request(h.ctx, zKey, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	h.advance(10 * time.Millisecond)
	if _, err := h.engine.Request(h.ctx, aKey, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}

	h.finishAndWait(m0.ID, successResult("m0"))
	mz := h.awaitStarted()
	if mz.PR != zKey || !mz.Priority {
		t.Fatalf("expected FIFO zrepo first, got %+v", mz)
	}
	h.finishAndWait(mz.ID, successResult("mz"))
	ma := h.awaitStarted()
	if ma.PR != aKey || !ma.Priority {
		t.Fatalf("expected FIFO arepo second, got %+v", ma)
	}
	h.finishAndWait(ma.ID, successResult("ma"))
	h.finishAndWait(bg3.ID, successResult("h3"))

	// Now normal slot is free for the queued legacy batch retry, with Priority=false.
	batchAttempt := h.awaitStarted()
	if batchAttempt.PR != state.NewPRKey("o", "bg", 2) || batchAttempt.Priority {
		t.Fatalf("legacy batch attempt = %+v", batchAttempt)
	}
	h.finishAndWait(batchAttempt.ID, successResult("h2"))
}

func TestDirectLocalManualSameRepoPreflightNotBlockedByWatchPreflight(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	var watchCalls, manualCalls atomic.Int32
	watchGate := make(chan struct{})
	watchStarted := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/same/pulls/{num}", func(w http.ResponseWriter, r *http.Request) {
		num := r.PathValue("num")
		if num == "1" {
			watchCalls.Add(1)
			select {
			case watchStarted <- struct{}{}:
			default:
			}
			select {
			case <-watchGate:
			case <-r.Context().Done():
				return
			}
		} else {
			manualCalls.Add(1)
		}
		fmt.Fprintf(w, `{"number":%s,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/same"}}}`, num)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	h.engine.executor = queueExecutor{h.exec, client}
	h.engine.watcher = localReads{h.watcher, client}
	h.watcher.results = []watch.Result{pullResult("o/same", "o", "same", openPull(1, "me", "abc"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	select {
	case <-watchStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("watch preflight did not start")
	}

	// Direct manual request on the SAME repo must NOT wait on watch PR #1's preflight.
	manualKey := state.NewPRKey("o", "same", 2)
	if _, err := h.engine.Request(h.ctx, manualKey, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.PR != manualKey || !manual.Priority || manualCalls.Load() != 1 {
		t.Fatalf("manual = %+v manualCalls=%d", manual, manualCalls.Load())
	}

	// Releasing watch preflight while manual already owns the 1/1 slot keeps watch queued until manual finishes.
	close(watchGate)
	h.expectNoStart()
	h.finishAndWait(manual.ID, successResult("abc"))

	watchAttempt := h.awaitStarted()
	if watchAttempt.PR != state.NewPRKey("o", "same", 1) || watchAttempt.Priority {
		t.Fatalf("watch = %+v", watchAttempt)
	}
	h.finishAndWait(watchAttempt.ID, successResult("abc"))
	if got := watchCalls.Load(); got != 2 {
		t.Fatalf("watchCalls = %d, want 2 (1 initial preflight before manual claimed slot + 1 after slot reopened)", got)
	}
}

func TestDirectLocalManualExplicitViaAllowlist(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/bg", "o", "bg", openPull(1, "me", "h1")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	bg := h.awaitStarted()
	// Unknown custom via must not borrow the direct-local express slot.
	customKey := state.NewPRKey("o", "custom", 9)
	if _, err := h.engine.Request(h.ctx, customKey, state.ReviewParams{}, "script"); err != nil {
		t.Fatal(err)
	}
	h.expectNoStart()
	h.finishAndWait(bg.ID, successResult("h1"))
	customAttempt := h.awaitStarted()
	if customAttempt.PR != customKey || customAttempt.Priority {
		t.Fatalf("custom via attempt = %+v, want Priority=false", customAttempt)
	}
	h.finishAndWait(customAttempt.ID, successResult("c1"))
}

func TestRecheckCapacityBusyMatchesPreparingPriority(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.start()
	defer h.stop()
	h.releasePoll()

	if err := h.engine.call(h.ctx, func() error {
		if h.engine.recheckCapacityBusy() {
			return fmt.Errorf("expected idle capacity before preparingPriority")
		}
		k := state.NewPRKey("o", "manual", 1)
		h.engine.preparingPriority = map[state.PRKey]*detailRead{k: {priority: true}}
		if !h.engine.recheckCapacityBusy() {
			return fmt.Errorf("expected busy capacity while preparingPriority fills concurrency")
		}
		delete(h.engine.preparingPriority, k)
		h.engine.preparing = map[string]*detailRead{"o/bg": {}}
		if !h.engine.recheckCapacityBusy() {
			return fmt.Errorf("recheck would reuse a pending review's slot")
		}
		delete(h.engine.preparing, "o/bg")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
