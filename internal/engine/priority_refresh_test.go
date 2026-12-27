package engine

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Each priority PR blocks on its second GET. A replaced or expired normal
// request receives a different head so stale reuse is observable.
type refreshProbe struct {
	local, other, normal atomic.Int32
	release              chan struct{}
}

func newRefreshProbe() (*gh.Client, *refreshProbe) {
	p := &refreshProbe{release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
		repo := r.PathValue("repo")
		head := "abc"
		switch repo {
		case "normal":
			if p.normal.Add(1) > 1 {
				head = "updated"
			}
		case "local", "other":
			reads := &p.local
			if repo == "other" {
				reads = &p.other
			}
			if reads.Add(1) > 1 {
				select {
				case <-p.release:
				case <-r.Context().Done():
					return
				}
			}
		}
		fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":%q},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, head, repo)
	})
	return admissionClient(mux), p
}

func TestPriorityRefreshWithNormalPreflight(t *testing.T) {
	for _, end := range []string{"timeout", "complete", "cancel", "expired", "new-head", "new-request"} {
		admissionTest(t, end, func(t *testing.T) {
			h := newPriorityHarness(t)
			h.cfg.Concurrency, h.cfg.WorkerConcurrency = 2, 2
			client, probe := newRefreshProbe()
			h.engine.executor = queueExecutor{h.exec, client}
			h.start()
			defer h.stop()
			h.releasePoll()
			held, release := h.engine.pool.TryAcquire("held"), h.engine.pool.TryAcquire("extra")
			if held == nil || release == nil {
				t.Fatal("could not fill pool")
			}
			defer held()
			defer release()
			local := queuedManual(t, h, "local", "up/local")
			time.Sleep(6 * time.Second)
			release()
			synctest.Wait()
			normal := state.NewPRKey("o", "normal", 1)
			if _, err := h.engine.Request(h.ctx, normal, state.ReviewParams{Model: "up/other"}, "script"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if probe.local.Load() != 2 || probe.normal.Load() != 1 || len(h.exec.started) != 0 {
				t.Fatalf("during refresh: local GETs=%d normal GETs=%d starts=%d", probe.local.Load(), probe.normal.Load(), len(h.exec.started))
			}
			wantReads, wantHead := int32(1), "abc"
			switch end {
			case "timeout":
				time.Sleep(time.Second - time.Nanosecond)
				synctest.Wait()
				if len(h.exec.started) != 0 {
					t.Fatal("normal PR took the protected worker before expiry")
				}
				time.Sleep(time.Nanosecond)
			case "complete", "expired", "new-head", "new-request":
				if end == "new-request" {
					if _, err := h.engine.Request(h.ctx, normal, state.ReviewParams{Model: "up/replaced"}, "script"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					wantReads, wantHead = 2, "updated"
				}
				close(probe.release)
				a := h.awaitStarted()
				if a.PR != local {
					t.Fatalf("lost the protected opening to %s", a.PR)
				}
				if end == "expired" {
					time.Sleep(5 * time.Second)
					wantReads, wantHead = 2, "updated"
				}
				if end == "new-head" {
					if err := h.injectOpenPull(normal, openPull(1, "me", "updated")); err != nil {
						t.Fatal(err)
					}
					wantReads, wantHead = 2, "updated"
				}
				h.finishAndWait(a.ID, ExecResult{})
			case "cancel":
				if err := h.engine.Cancel(h.ctx, local); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			if len(h.exec.started) != 1 || h.engine.Snapshot().Running != 1 {
				t.Fatalf("normal PR did not wake on %s: %+v", end, h.engine.Snapshot())
			}
			a := h.awaitStarted()
			if a.PR != normal || a.Priority || a.Preflight == nil || a.Preflight.HeadSHA != wantHead || a.Head != wantHead || probe.normal.Load() != wantReads {
				t.Fatalf("normal attempt=%+v GETs=%d, want %s after %d GETs", a, probe.normal.Load(), wantHead, wantReads)
			}
			h.finishAndWait(a.ID, ExecResult{})
		})
	}
}

type slowHandoffWatcher struct {
	*fakeWatcher
	resume <-chan struct{}
}

func (w slowHandoffWatcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	if repo == "o/local" {
		<-w.resume
	}
	return w.fakeWatcher.Scope(cfg, repo)
}

func TestPriorityRefreshWhenDetailExpiresDuringHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, probe := newRefreshProbe()
		h, x, bg := startAdmissionFanout(t, 1, 1, client, 2)
		key := queuedManual(t, h, "local", "up/bg")
		resume := make(chan struct{})
		if err := h.engine.call(h.ctx, func() error {
			h.engine.watcher = slowHandoffWatcher{h.watcher, resume}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// The initial scan still sees a fresh detail. The final policy
		// check crosses the freshness boundary on the admitted lane.
		time.Sleep(5*time.Second - time.Nanosecond)
		close(bg[0].release)
		synctest.Wait()
		time.Sleep(time.Nanosecond)
		close(resume)
		synctest.Wait()
		if probe.local.Load() != 2 || len(x.calls) != 0 || x.pool.InUse() != 0 {
			t.Fatalf("handoff lost its opening: GETs=%d pool=%+v", probe.local.Load(), x.pool.Snapshot())
		}
		close(probe.release)
		manual := x.next(t, key.Repo)
		if err := h.engine.Cancel(h.ctx, key); err != nil {
			t.Fatal(err)
		}
		h.waitFinish(manual.attempt.ID)
		tail := x.next(t, "bg")
		close(tail.release)
		h.waitFinish(tail.attempt.ID)
	})
}

func TestPriorityRefreshAndReadyPRKeepBothOpenings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, probe := newRefreshProbe()
		h, x, bg := startAdmissionFanout(t, 2, 2, client, 3)
		local := queuedManual(t, h, "local", "up/local")
		time.Sleep(4 * time.Second)
		ready := queuedManual(t, h, "ready", "up/bg")
		time.Sleep(2 * time.Second)
		h.engine.DocChanged(local)
		synctest.Wait()
		if probe.local.Load() != 2 {
			t.Fatal("expected a refresh while the ready PR's model was saturated")
		}

		// The read already owns a PR slot. Both openings must survive even
		// when the ready PR becomes feasible before the actor can rescan.
		resume := make(chan struct{})
		h.engine.send(func() { <-resume })
		synctest.Wait()
		for _, call := range bg {
			close(call.release)
		}
		synctest.Wait()
		s := x.pool.Snapshot()
		close(resume)
		if s.Active != 0 || s.Waiting != 1 {
			t.Fatalf("background displaced the refresh: %+v", s)
		}
		first := x.next(t, ready.Repo)
		close(probe.release)
		second := x.next(t, local.Repo)
		for _, c := range []admissionCall{first, second} {
			if err := h.engine.Cancel(h.ctx, c.attempt.PR); err != nil {
				t.Fatal(err)
			}
			h.waitFinish(c.attempt.ID)
		}
		tail := x.next(t, "bg")
		close(tail.release)
		h.waitFinish(tail.attempt.ID)
	})
}

func TestPriorityRefreshProtectsItsOwnModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 2, 4
		h.cfg.Providers = []store.ProviderConfig{{Name: "up"}}
		h.cfg.Models = map[string]store.ModelSettings{
			"up/local": {MaxConcurrency: 1}, "up/a": {MaxConcurrency: 1}, "up/b": {MaxConcurrency: 1},
		}
		client, probe := newRefreshProbe()
		h.engine.executor = queueExecutor{h.exec, client}
		h.start()
		defer h.stop()
		h.releasePoll()
		if _, err := h.engine.Request(h.ctx, state.NewPRKey("o", "bg", 1), state.ReviewParams{Model: "up/bg"}, "script"); err != nil {
			t.Fatal(err)
		}
		bg := h.awaitStarted()
		p := h.engine.pool
		a, b, extra := p.TryAcquire("up/a"), p.TryAcquire("up/b"), p.TryAcquire("extra")
		if a == nil || b == nil || extra == nil {
			t.Fatal("could not fill pool")
		}
		defer a()
		defer b()
		defer extra()
		local := queuedManual(t, h, "local", "up/local")
		h.advance(time.Millisecond)
		time.Sleep(4 * time.Second)
		first := queuedManual(t, h, "a", "up/a")
		later := queuedManual(t, h, "b", "up/b")
		time.Sleep(2 * time.Second)
		h.engine.DocChanged(local)
		synctest.Wait()
		if probe.local.Load() != 2 {
			t.Fatal("local refresh did not start")
		}

		// The background review and the refresh leave room for one new
		// start. B cannot use the refresh's PR slot while that GET runs.
		resume := make(chan struct{})
		h.engine.send(func() { <-resume })
		synctest.Wait()
		a()
		b()
		extra()
		stolen := p.TryAcquire("up/local")
		spare := p.TryAcquire("up/b")
		close(resume)
		if stolen != nil {
			stolen()
			t.Fatal("the next ready PR displaced the in-flight refresh's model")
		}
		if spare == nil {
			t.Fatal("protected more fresh starts than the PR budget allows")
		}
		defer spare()
		one := h.awaitStarted()
		close(probe.release)
		two := h.awaitStarted()
		if one.PR != first || two.PR != local {
			t.Fatalf("started %s and %s, want %s and %s", one.PR, two.PR, first, local)
		}
		h.finishAndWait(one.ID, ExecResult{})
		spare()
		next := h.awaitStarted()
		if next.PR != later {
			t.Fatalf("got %s, want %s", next.PR, later)
		}
		h.finishAndWait(next.ID, ExecResult{})
		h.finishAndWait(two.ID, ExecResult{})
		h.finishAndWait(bg.ID, ExecResult{})
	})
}

func TestPriorityRefreshGuardsExpireIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPriorityHarness(t)
		h.cfg.Concurrency, h.cfg.WorkerConcurrency = 2, 2
		client, probe := newRefreshProbe()
		h.engine.executor = queueExecutor{h.exec, client}
		h.start()
		defer h.stop()
		h.releasePoll()
		p := h.engine.pool
		a, b := p.TryAcquire("a"), p.TryAcquire("b")
		if a == nil || b == nil {
			t.Fatal("could not fill pool")
		}
		defer a()
		defer b()
		first := queuedManual(t, h, "local", "up/a")
		second := queuedManual(t, h, "other", "up/b")
		time.Sleep(6 * time.Second)
		a()
		synctest.Wait()
		time.Sleep(time.Second / 2)
		b()
		synctest.Wait()
		if probe.local.Load() != 2 || probe.other.Load() != 2 || p.TryAcquire("bg") != nil {
			t.Fatal("both refreshes should protect a worker")
		}
		// Only the first guard is due. The second still protects one worker.
		time.Sleep(time.Second / 2)
		synctest.Wait()
		spare := p.TryAcquire("bg")
		if spare == nil {
			t.Fatal("first guard was extended by a later refresh")
		}
		defer spare()
		if p.TryAcquire("bg") != nil {
			t.Fatal("second guard expired with the first")
		}
		if err := h.engine.Cancel(h.ctx, first); err != nil {
			t.Fatal(err)
		}
		close(probe.release)
		got := h.awaitStarted()
		if got.PR != second || !got.Priority {
			t.Fatalf("wrong PR after cancellation: %+v", got)
		}
		h.finishAndWait(got.ID, ExecResult{})
		spare()
		synctest.Wait()
		if p.AvailableSlots() != 2 || p.InUse() != 0 || len(h.exec.started) != 0 {
			t.Fatalf("leaked worker or stale start: %+v", p.Snapshot())
		}
	})
}
