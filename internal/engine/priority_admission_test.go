package engine

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Exercise the real context lane, survey, planner and queued direction workers.
// Only the model stream is scripted. Each blocked call owns a real pool worker.
type admissionExecutor struct {
	pool       *review.WorkerPool
	client     *gh.Client
	calls      chan admissionCall
	directions []int
	leaders    atomic.Int32
	allReady   chan struct{}
}

type admissionCall struct {
	attempt Attempt
	release chan struct{}
	done    <-chan struct{}
}

func (x *admissionExecutor) PreflightClient() *gh.Client { return x.client }

func (x *admissionExecutor) Run(ctx context.Context, cfg store.Config, a Attempt, _ func(Progress)) ExecResult {
	model := cfg.Model
	if a.Params.Model != "" {
		model = a.Params.Model
	}
	file := &diff.File{
		Path: "x.go", Status: diff.StatusModified, Added: 101,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}},
	}
	done := make(chan struct{})
	defer close(done)
	stream := &admissionStream{admissionExecutor: x, attempt: a, done: done}
	_, err := review.Run(ctx, review.Options{
		Input:  &source.ReviewInput{Mode: source.ModePR, Head: a.Head, Diff: &diff.Set{Files: []*diff.File{file}}},
		Client: stream, Model: model, Pool: x.pool, Priority: a.Priority,
		Intensity: store.IntensityHeavy, MaxDirections: -1, DisableBuiltInChecklists: true,
	})
	return ExecResult{Err: err}
}

type admissionStream struct {
	*admissionExecutor
	attempt Attempt
	done    <-chan struct{}
	arrived atomic.Bool
}

func (s *admissionStream) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		response, block := `{"findings":[]}`, true
		switch {
		case strings.Contains(task, "# Your task: survey the change"):
			response, block = "1. Purpose\nSmall change.\n2. Facts\nUpdated file.\n3. Open questions\nNone.", s.attempt.Priority
		case strings.Contains(task, "# Next task: plan the review"):
			n := 1
			if !s.attempt.Priority {
				n = s.directions[s.attempt.PR.Number-1]
			}
			dirs := make([]string, n)
			for i := range dirs {
				dirs[i] = fmt.Sprintf(`{"name":"d%d","focus":"check %d","questions":["ok?"]}`, i, i)
			}
			response = `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[` + strings.Join(dirs, ",") + `]}`
			block = false
		}
		// The first response opens the per-PR launch gate. Wait for each
		// background PR's first direction before letting siblings compete;
		// otherwise earlier PRs can fill the pool before the last gate opens.
		if block && !s.attempt.Priority {
			if !s.arrived.Swap(true) && int(s.leaders.Add(1)) == len(s.directions) {
				close(s.allReady)
			}
			select {
			case <-s.allReady:
			case <-ctx.Done():
				return
			}
		}
		if !yield(llm.Event{Kind: llm.EventTextDelta, Text: response}, nil) {
			return
		}
		if block {
			call := admissionCall{attempt: s.attempt, release: make(chan struct{}), done: s.done}
			select {
			case s.calls <- call:
			case <-ctx.Done():
				return
			}
			select {
			case <-call.release:
			case <-ctx.Done():
				return
			}
		}
		yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
	}
}

// Run the real worker grace and shutdown timers on virtual time. Wait settles
// every runnable goroutine before a check, without advancing to the next timer.
func admissionTest(t *testing.T, name string, test func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

func admissionClient(handler http.Handler) *gh.Client {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return w.Result(), nil
	})
	return &gh.Client{BaseURL: "https://admission.test", HTTP: &http.Client{Transport: transport}}
}

func (x *admissionExecutor) next(t *testing.T, repo string) admissionCall {
	t.Helper()
	synctest.Wait()
	select {
	case c := <-x.calls:
		if c.attempt.PR.Repo != repo {
			t.Fatalf("next worker went to %s, want %s (pool %+v)", c.attempt.PR, repo, x.pool.Snapshot())
		}
		return c
	default:
		t.Fatalf("no worker for %s (pool %+v)", repo, x.pool.Snapshot())
		return admissionCall{}
	}
}

func startAdmissionFanout(t *testing.T, workers, prs int, client *gh.Client, directions ...int) (*harness, *admissionExecutor, []admissionCall) {
	t.Helper()
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency, h.cfg.WorkerConcurrency = prs, workers
	h.cfg.Model = "up/bg"
	h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
	h.cfg.Models = map[string]store.ModelSettings{"up/bg": {MaxConcurrency: workers}, "up/local": {MaxConcurrency: 1}}
	var pulls []gh.Pull
	var total int
	for i, n := range directions {
		pulls = append(pulls, openPull(i+1, "me", "abc"))
		total += n
	}
	h.watcher.results = []watch.Result{pullResult("o/bg", "o", "bg", pulls...)}
	x := &admissionExecutor{
		pool: h.engine.pool, client: client, calls: make(chan admissionCall, workers),
		directions: directions, allReady: make(chan struct{}),
	}
	h.engine.executor = x
	h.start()
	t.Cleanup(h.stop)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	synctest.Wait()
	if s := x.pool.Snapshot(); int(x.leaders.Load()) != len(directions) || s.Active != workers || s.Waiting != total-workers {
		t.Fatalf("fanout leaders=%d, want %d, pool=%+v", x.leaders.Load(), len(directions), s)
	}
	active := make([]admissionCall, workers)
	for i := range active {
		active[i] = x.next(t, "bg")
	}
	return h, x, active
}

func TestPriorityAdmissionBeforeBackgroundFanout(t *testing.T) {
	for _, tc := range []struct {
		via, model   string
		workers, prs int
		directions   []int
	}{
		// Six of ten PRs running, twenty workers active and eighteen waiting.
		{"cli", "up/local", 20, 10, []int{8, 6, 6, 6, 6, 6}},
		// The sole background lane becomes idle on release, but has waiters.
		{"tray", "up/bg", 1, 1, []int{3}},
	} {
		admissionTest(t, tc.via, func(t *testing.T) {
			h, x, bg := startAdmissionFanout(t, tc.workers, tc.prs, nil, tc.directions...)
			key := state.NewPRKey("o", "local", 2)
			id, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: tc.model}, tc.via)
			if err != nil || id != "" || h.engine.Snapshot().Running != len(tc.directions) {
				t.Fatalf("saturated pool must leave the manual request queued: id=%q err=%v running=%d", id, err, h.engine.Snapshot().Running)
			}
			waiting := x.pool.Snapshot().Waiting
			close(bg[0].release)
			manual := x.next(t, key.Repo)
			if manual.attempt.PR != key || !manual.attempt.Priority || x.pool.InUse() != tc.workers || x.pool.InUseFor(tc.model) != 1 || x.pool.Snapshot().Waiting != waiting {
				t.Fatalf("priority=%v pool=%+v", manual.attempt.Priority, x.pool.Snapshot())
			}
			if err := h.engine.Cancel(h.ctx, key); err != nil {
				t.Fatal(err)
			}
			if got := h.waitFinish(manual.attempt.ID); got.Outcome != state.OutcomeStopped {
				t.Fatalf("manual outcome=%s", got.Outcome)
			}
			ids := map[string]bool{bg[0].attempt.ID: true}
			for _, c := range bg[1:] {
				ids[c.attempt.ID] = true
				close(c.release)
			}
			for range waiting {
				next := x.next(t, "bg")
				ids[next.attempt.ID] = true
				close(next.release)
			}
			for id := range ids {
				if got := h.waitFinish(id); got.Outcome != state.OutcomeSucceeded {
					t.Fatalf("background outcome=%s error=%s", got.Outcome, got.Error)
				}
			}
			if got := x.pool.Snapshot(); got.Active != 0 || got.Waiting != 0 || x.pool.AvailableSlots() != tc.workers {
				t.Fatalf("pool leaked after cancellation: %+v", got)
			}
		})
	}
}

func TestPriorityAdmissionPreflightUnderLoad(t *testing.T) {
	for _, action := range []string{"start", "refresh", "cancel", "shutdown"} {
		admissionTest(t, action, func(t *testing.T) {
			started, respond := make(chan struct{}), make(chan struct{})
			var reads atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /repos/o/{repo}/pulls/{num}", func(w http.ResponseWriter, r *http.Request) {
				if r.PathValue("repo") == "local" && reads.Add(1) == 1 {
					close(started)
					select {
					case <-respond:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprintf(w, `{"number":%s,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, r.PathValue("num"), r.PathValue("repo"))
			})
			h, x, bg := startAdmissionFanout(t, 1, 1, admissionClient(mux), 3)
			key := state.NewPRKey("o", "local", 2)
			if id, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "up/local"}, "cli"); err != nil || id != "" {
				t.Fatalf("manual request id=%q err=%v", id, err)
			}
			synctest.Wait()
			select {
			case <-started:
			default:
				t.Fatal("manual preflight did not start under load")
			}

			// The first released worker is usable by background work throughout
			// the blocked HTTP read. One further background worker remains queued.
			close(bg[0].release)
			second := x.next(t, "bg")
			close(respond)
			synctest.Wait()
			for range 3 {
				h.engine.DocChanged(key)
			}
			h.barrier()
			if got := x.pool.Snapshot(); got.Active != 1 || got.Waiting != 1 || h.engine.Snapshot().Running != 1 || reads.Load() != 1 {
				t.Fatalf("waiting for worker: pool=%+v running=%d GETs=%d", got, h.engine.Snapshot().Running, reads.Load())
			}
			if action == "shutdown" {
				h.cancel()
				<-second.done // review.Run has unwound before we inspect the pool.
				h.stop()
				synctest.Wait()
				if h.engine.shutdownGraceExpired {
					t.Fatal("engine abandoned the attempt during shutdown")
				}
				if s := x.pool.Snapshot(); s.Active != 0 || s.Waiting != 0 || x.pool.AvailableSlots() != 1 {
					t.Fatalf("shutdown leaked pool state: %+v", s)
				}
				rel := x.pool.TryAcquire("up/bg")
				if rel == nil {
					t.Fatal("shutdown stranded a priority reservation")
				}
				rel()
				return
			}
			if action == "cancel" {
				if err := h.engine.Cancel(h.ctx, key); err != nil {
					t.Fatal(err)
				}
			}
			wantReads := int32(1)
			if action == "refresh" {
				// Only the global pool is full. Refresh ahead of the next
				// release so a queued background direction cannot take it.
				time.Sleep(5 * time.Second)
				h.engine.DocChanged(key)
				synctest.Wait()
				wantReads = 2
			}
			close(second.release)
			if action == "start" || action == "refresh" {
				c := x.next(t, key.Repo)
				if !c.attempt.Priority || c.attempt.Preflight == nil || c.attempt.Preflight.HeadSHA != "abc" || reads.Load() != wantReads {
					t.Fatalf("unexpected preflight: %+v GETs=%d", c.attempt.Preflight, reads.Load())
				}
				if err := h.engine.Cancel(h.ctx, key); err != nil {
					t.Fatal(err)
				}
				h.waitFinish(c.attempt.ID)
			}
			last := x.next(t, "bg")
			close(last.release)
			if got := h.waitFinish(bg[0].attempt.ID); got.Outcome != state.OutcomeSucceeded {
				t.Fatalf("background outcome=%s error=%s", got.Outcome, got.Error)
			}
		})
	}
}

func TestPriorityAdmissionCappedEndpointDoesNotBlockAnother(t *testing.T) {
	for _, tc := range []struct{ name, a, b string }{
		{"same-member", "up/busy", "up/busy"},
		{"equivalent-pools", "@one", "@two"},
	} {
		admissionTest(t, tc.name, func(t *testing.T) { testPriorityAdmissionCappedEndpoint(t, tc.a, tc.b) })
	}
}

func testPriorityAdmissionCappedEndpoint(t *testing.T, modelA, modelB string) {
	h := newPriorityHarness(t)
	h.cfg.Concurrency, h.cfg.WorkerConcurrency = 1, 3
	h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
	h.cfg.Models = map[string]store.ModelSettings{"up/busy": {MaxConcurrency: 1}, "up/other": {MaxConcurrency: 1}}
	h.cfg.Pools = map[string]store.PoolConfig{
		"one": {Strategy: store.PoolStrategyRoundRobin, Models: []string{"up/busy", "up/other"}},
		"two": {Strategy: store.PoolStrategyRoundRobin, Models: []string{"other", "up/busy", "busy"}},
	}
	var gets [4]atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("repo")
		n := gets[repo[0]-'a'].Add(1)
		fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"head%d"},"user":{"login":"me"},"base":{"repo":{"full_name":"o/%s"}}}`, n, repo)
	})
	h.engine.executor = queueExecutor{h.exec, admissionClient(mux)}
	h.start()
	defer h.stop()
	h.releasePoll()
	busy, other := h.engine.pool.TryAcquire("up/busy"), h.engine.pool.TryAcquire("up/other")
	global := h.engine.pool.TryAcquire("up/extra")
	if busy == nil || other == nil || global == nil {
		t.Fatal("could not fill pool")
	}
	defer busy()
	defer other()
	defer global()
	a := queuedManual(t, h, "a", modelA)
	b := queuedManual(t, h, "b", modelB)
	c := queuedManual(t, h, "c", "up/free")
	if gets[0].Load() != 1 || gets[1].Load() != 0 || gets[2].Load() != 1 {
		t.Fatalf("wanted one read per pending endpoint, got %d/%d/%d", gets[0].Load(), gets[1].Load(), gets[2].Load())
	}
	global()
	first := h.awaitStarted()
	if first.PR != c || !first.Priority || first.Params.Model != "up/free" {
		t.Fatalf("blocked model held up C: %+v", first)
	}
	h.finishAndWait(first.ID, successResult("head1"))
	if err := h.engine.Cancel(h.ctx, b); err != nil {
		t.Fatal(err)
	}
	busy()
	next := h.awaitStarted()
	if next.PR != a || !next.Priority || next.Head != "head1" || gets[0].Load() != 1 {
		t.Fatalf("unexpected resumed request %+v, reads=%d", next, gets[0].Load())
	}
	h.finishAndWait(next.ID, successResult("head1"))
}

func TestPriorityShutdownCancelsBeforeWithdrawingWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, x, bg := startAdmissionFanout(t, 1, 1, nil, 2)
		queuedManual(t, h, "local", "up/local")
		// Hold the actor across the release. Observe the pool synchronously at
		// cancellation so this test doesn't depend on the woken worker winning a race.
		resume := make(chan struct{})
		atCancel := make(chan review.PoolSnapshot, 1)
		h.engine.send(func() {
			<-resume
			ra := h.engine.prs[bg[0].attempt.PR].running
			cancel := ra.cancel
			ra.cancel = func() {
				ra.cancel = cancel
				atCancel <- x.pool.Snapshot()
				cancel()
			}
			h.engine.beginShutdown()
		})
		synctest.Wait()
		close(bg[0].release)
		synctest.Wait()
		close(resume)
		s := <-atCancel
		<-bg[0].done
		h.stop()
		synctest.Wait()
		if s.Active != 0 || s.Waiting != 1 || len(x.calls) != 0 || x.pool.AvailableSlots() != 1 {
			t.Fatalf("at cancellation=%+v calls=%d final=%+v", s, len(x.calls), x.pool.Snapshot())
		}
	})
}

func TestPriorityAdmissionSimultaneousReleases(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		prs, want   int
	}{
		{"two-ready", "up/shared", 2, 2},
		{"one-express-slot", "up/shared", 1, 1},
		{"one-model-slot", "up/local", 2, 1},
	} {
		admissionTest(t, tc.name, func(t *testing.T) {
			h, x, bg := startAdmissionFanout(t, 2, tc.prs, nil, 3)
			keys := []state.PRKey{state.NewPRKey("o", "local", 1), state.NewPRKey("o", "local", 2)}
			for i, via := range []string{"cli", "tray"} {
				if id, err := h.engine.Request(h.ctx, keys[i], state.ReviewParams{Model: tc.model}, via); err != nil || id != "" {
					t.Fatalf("request %d: id=%q err=%v", i, id, err)
				}
			}

			// Both workers finish while the actor is busy. Only the releases
			// that a ready PR can use should survive the ordinary refill.
			resume := make(chan struct{})
			h.engine.send(func() { <-resume })
			synctest.Wait()
			close(bg[0].release)
			close(bg[1].release)
			synctest.Wait()
			s := x.pool.Snapshot()
			close(resume)
			if s.Active != 2-tc.want || s.Waiting != tc.want-1 {
				t.Fatalf("want %d priority openings, pool=%+v", tc.want, s)
			}
			var tail admissionCall
			if tc.want == 1 {
				tail = x.next(t, "bg")
			}
			started := make(map[state.PRKey]bool)
			for range tc.want {
				call := x.next(t, "local")
				started[call.attempt.PR] = true
			}
			if !started[keys[0]] || len(started) != tc.want || x.pool.InUseFor(tc.model) != tc.want || x.pool.InUse() != 2 {
				t.Fatalf("started=%v pool=%+v", started, x.pool.Snapshot())
			}
			for i := len(keys) - 1; i >= 0; i-- {
				if err := h.engine.Cancel(h.ctx, keys[i]); err != nil {
					t.Fatal(err)
				}
			}
			if tc.want == 2 {
				tail = x.next(t, "bg")
			}
			close(tail.release)
			synctest.Wait()
			if s := x.pool.Snapshot(); s.Active != 0 || s.Waiting != 0 || x.pool.AvailableSlots() != 2 {
				t.Fatalf("leaked grants: %+v", s)
			}
		})
	}
}
