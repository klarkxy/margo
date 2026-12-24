package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPreflightSlotRefill(t *testing.T) {
	for _, change := range []string{"waiting", "cancel", "head"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Concurrency = 2
			h.cfg.Watch.Debounce = "1ms"
			h.watcher.results = []watch.Result{pullResult("o/a", "o", "a", openPull(1, "me", "abc"))}
			var calls [3]atomic.Int32
			var current atomic.Value
			current.Store("abc")
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			mux := http.NewServeMux()
			mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
				repo := r.PathValue("repo")
				calls[repo[0]-'a'].Add(1)
				head := "abc"
				if repo == "b" {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				if repo == "c" {
					head = current.Load().(string)
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":%q},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, head, repo)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
			h.engine.executor = queueExecutor{h.exec, client}
			h.engine.watcher = localReads{h.watcher, client}
			h.start()
			defer h.stop()
			defer unblock()
			h.releasePoll()
			h.advance(time.Millisecond)
			a := h.awaitStarted()
			c := state.NewPRKey("o", "c", 1)
			if err := h.engine.call(h.ctx, func() error {
				for _, repo := range []string{"b", "c"} {
					h.engine.observeOpenPull(state.NewPRKey("o", repo, 1), openPull(1, "me", "abc"), h.clock.Now().Add(-time.Second))
				}
				h.engine.decideAndDispatch(nil)
				if h.engine.prs[c].detail != nil {
					return fmt.Errorf("C preflight dispatched while B already covers the last slot")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			unblock()
			b := h.awaitStarted()
			if a.PR.Repo != "a" || b.PR.Repo != "b" {
				t.Fatalf("order %v %v", a.PR, b.PR)
			}
			for range 8 {
				h.engine.DocChanged(c)
			}
			h.barrier()
			if calls[2].Load() != 0 {
				t.Fatal("C read while full")
			}
			switch change {
			case "cancel":
				if err := h.engine.Cancel(h.ctx, c); err != nil {
					t.Fatal(err)
				}
			case "head":
				current.Store("def")
				if err := h.injectOpenPull(c, openPull(1, "me", "def")); err != nil {
					t.Fatal(err)
				}
				h.advance(time.Millisecond)
			}
			h.finishAndWait(b.ID, successResult("abc"))
			if change != "cancel" {
				next := h.awaitStarted()
				if next.PR != c || next.Head != current.Load().(string) || calls[2].Load() != 1 {
					t.Fatalf("C=%+v GETs=%d", next, calls[2].Load())
				}
				h.finishAndWait(next.ID, successResult(next.Head))
			}
			h.finishAndWait(a.ID, successResult("abc"))
			h.barrier()
			if calls[0].Load() != 1 || calls[1].Load() != 1 || change == "cancel" && calls[2].Load() != 0 {
				t.Fatalf("GETs=%d/%d/%d", calls[0].Load(), calls[1].Load(), calls[2].Load())
			}
		})
	}
}

func TestPreflightSecondaryLimit403(t *testing.T) {
	h := newHarness(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit."}`)
	}))
	defer srv.Close()
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	h.engine.executor = queueExecutor{h.exec, client}
	h.engine.watcher = localReads{h.watcher, client}
	h.engine.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
	h.start()
	defer h.stop()
	h.releasePoll()
	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	q := &prepareQueue{harness: h}
	q.waitCooldown("o/other", "shared", 2*time.Minute)
	h.advance(time.Minute)
	v, _ := findPRView(h.engine.Snapshot(), key)
	if v.Reason != "github_read_rate_limit" || v.VerificationPending || h.book.Request(key) == nil || len(h.engine.Attempts("", 10)) != 0 || calls.Load() != 1 {
		t.Fatalf("PR=%+v GETs=%d", v, calls.Load())
	}
	q.checkStarts(0)
}

func TestPreflightPriorityRefill(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		var calls [3]atomic.Int32
		gates := map[string]chan struct{}{"b": make(chan struct{}), "e": make(chan struct{}), "d": make(chan struct{})}
		started := make(chan string, 8)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
			repo := r.PathValue("repo")
			calls[strings.Index("bed", repo)].Add(1)
			started <- repo
			select {
			case <-gates[repo]:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, repo)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		e := h.engine
		e.executor = queueExecutor{h.exec, client}
		e.watcher = localReads{h.watcher, client}
		h.start()
		defer h.stop()
		h.releasePoll()
		d := state.NewPRKey("o", "d", 1)
		if err := e.call(h.ctx, func() error {
			now := h.clock.Now().Add(-time.Hour)
			for _, repo := range []string{"b", "e"} {
				k := state.NewPRKey("o", repo, 1)
				e.observeOpenPull(k, openPull(1, "me", "abc"), now)
				if repo == "b" {
					e.prs[k].summaries = []policy.AttemptSummary{{Head: "abc", Trigger: policy.TriggerWatch, Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassGitHubTransient, FinishedAt: now}}
				}
			}
			e.preferFresh = true
			e.decideAndDispatch(nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("missing initial preflight")
			}
		}
		if err := h.injectOpenPull(d, openPull(1, "me", "abc")); err != nil {
			t.Fatal(err)
		}
		h.advance(time.Millisecond)
		for _, repo := range []string{"b", "e", "d"} {
			close(gates[repo])
			a := h.awaitStarted()
			if a.PR.Repo != repo || repo == "b" && a.Retry != 1 {
				t.Fatalf("want %s, got %+v", repo, a)
			}
			if repo != "d" {
				if err := e.call(h.ctx, func() error {
					if e.prs[d].detail != nil || calls[2].Load() != 0 {
						return fmt.Errorf("D preflight started before vacancy after %s", repo)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if repo == "b" {
				defer h.finishAndWait(a.ID, successResult("abc"))
			} else {
				h.finishAndWait(a.ID, successResult("abc"))
			}
		}
		for i := range calls {
			if calls[i].Load() != 1 {
				t.Fatalf("GETs B/E/D=%d/%d/%d", calls[0].Load(), calls[1].Load(), calls[2].Load())
			}
		}
	})

	t.Run("manual_fast_lane", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Concurrency = 2
		h.cfg.Watch.Debounce = "1ms"
		var calls [4]atomic.Int32
		gates := map[string]chan struct{}{
			"b": make(chan struct{}),
			"e": make(chan struct{}),
			"d": make(chan struct{}),
			"f": make(chan struct{}),
		}
		started := make(chan string, 8)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /repos/o/{repo}/pulls/1", func(w http.ResponseWriter, r *http.Request) {
			repo := r.PathValue("repo")
			calls[strings.Index("bedf", repo)].Add(1)
			started <- repo
			select {
			case <-gates[repo]:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/%s"}}}`, repo)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		e := h.engine
		e.executor = queueExecutor{h.exec, client}
		e.watcher = localReads{h.watcher, client}
		h.start()
		defer h.stop()
		h.releasePoll()
		if err := e.call(h.ctx, func() error {
			now := h.clock.Now().Add(-time.Hour)
			for _, repo := range []string{"b", "e"} {
				e.observeOpenPull(state.NewPRKey("o", repo, 1), openPull(1, "me", "abc"), now)
			}
			e.decideAndDispatch(nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("missing initial preflight")
			}
		}
		// First direct manual request immediately takes the +1 express preflight slot.
		d := state.NewPRKey("o", "d", 1)
		if _, err := e.Request(h.ctx, d, state.ReviewParams{}, "tray"); err != nil {
			t.Fatal(err)
		}
		select {
		case repo := <-started:
			if repo != "d" {
				t.Fatalf("express preflight repo = %q, want d", repo)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("direct manual preflight did not start on express slot")
		}
		// A second manual request waits while the single express slot is occupied.
		f := state.NewPRKey("o", "f", 1)
		if _, err := e.Request(h.ctx, f, state.ReviewParams{}, "cli"); err != nil {
			t.Fatal(err)
		}
		if err := e.call(h.ctx, func() error {
			if e.prs[f].detail != nil || calls[3].Load() != 0 {
				return fmt.Errorf("second manual preflight started beyond express +1 cap")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Release background b and e, then manual d: all three run concurrently (2 watch + 1 express manual).
		close(gates["b"])
		ab := h.awaitStarted()
		close(gates["e"])
		ae := h.awaitStarted()
		close(gates["d"])
		ad := h.awaitStarted()
		if ad.PR != d || ad.Trigger != policy.TriggerManual || !ad.Priority {
			t.Fatalf("want priority manual d, got %+v", ad)
		}
		if err := e.call(h.ctx, func() error {
			if e.prs[f].detail != nil || calls[3].Load() != 0 {
				return fmt.Errorf("second manual preflight started while express slot still running")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Finishing d frees the express slot immediately for f while b and e keep running.
		h.finishAndWait(ad.ID, successResult("abc"))
		select {
		case repo := <-started:
			if repo != "f" {
				t.Fatalf("next express preflight repo = %q, want f", repo)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("second manual preflight did not take freed express slot")
		}
		close(gates["f"])
		af := h.awaitStarted()
		if af.PR != f || !af.Priority {
			t.Fatalf("want priority manual f, got %+v", af)
		}
		h.finishAndWait(af.ID, successResult("abc"))
		h.finishAndWait(ab.ID, successResult("abc"))
		h.finishAndWait(ae.ID, successResult("abc"))
		for i := range calls {
			if calls[i].Load() != 1 {
				t.Fatalf("GETs B/E/D/F=%d/%d/%d/%d", calls[0].Load(), calls[1].Load(), calls[2].Load(), calls[3].Load())
			}
		}
	})
}
