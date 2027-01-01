package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestRecoveryDetailDuringPoll(t *testing.T) {
	for _, scenario := range []string{"success", "server", "cancel", "head", "identity"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "1ms"
			key := state.NewPRKey("o", "r", 1)
			for range 3 {
				h.watcher.results = append(h.watcher.results, pullResult("o/r", "o", "r", openPull(1, "me", "abc")))
			}
			if scenario == "head" {
				h.watcher.results[2].Repos[0].Pulls[0].HeadSHA = "def"
			}
			var gets atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := gets.Add(1)
				if n == 2 {
					close(started)
					<-release
				}
				if n > 2 || (scenario == "server" && n == 2) {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"abc"},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/r"}}}`)
			}))
			defer srv.Close()
			client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
			client.HTTP.Transport = lateTransport{client.HTTP.Transport}
			e := h.engine
			e.executor = queueExecutor{h.exec, client}
			e.watcher = localReads{h.watcher, client}
			e.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
			host, id := client.ReadIdentity()
			k := policy.GitHubReadKey{Host: host, Identity: id, Repo: "o/r", Operation: "get_pr"}
			// Seed a prior outage separately from the two recovery confirmations.
			seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
			defer seed.Close()
			_, err := (&gh.Client{BaseURL: seed.URL, HTTP: seed.Client()}).GetPR(h.ctx, "o", "r", 1)
			permit, _ := e.reads.Acquire(h.ctx, k)
			permit.Record(err)
			h.start()
			defer h.stop()
			defer unblock()
			h.releasePoll()
			h.advance(time.Minute)
			select {
			case <-started:
			case <-time.After(4 * time.Second):
				t.Fatalf("missing recovery probe: GETs=%d", gets.Load())
			}
			var done <-chan struct{}
			if err := e.call(h.ctx, func() error { done = e.prs[key].detail.done; return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := e.RefreshWatch(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.releasePoll()
			h.advance(10 * time.Minute)
			h.releasePoll()
			switch scenario {
			case "cancel":
				if err := e.Cancel(h.ctx, key); err != nil {
					t.Fatal(err)
				}
			case "identity":
				if err := e.call(h.ctx, func() error {
					other := &gh.Client{BaseURL: srv.URL, HTTP: client.HTTP, User: "other"}
					e.watcher = localReads{h.watcher, other}
					e.executor = queueExecutor{h.exec, other}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("probe still running")
			}
			h.barrier()
			if scenario == "success" {
				select {
				case a := <-h.exec.started:
					h.finishAndWait(a.ID, successResult("abc"))
				case <-time.After(time.Second):
					t.Fatalf("GETs=%d PR=%+v", gets.Load(), e.Snapshot().PRs[0])
				}
				if gets.Load() != 2 || len(e.Attempts("", 10)) != 1 {
					t.Fatalf("GETs=%d attempts=%d", gets.Load(), len(e.Attempts("", 10)))
				}
				return
			}
			if scenario == "server" {
				s := e.reads.Check(k)
				if s.Allowed || !s.Until.Equal(h.clock.Now().Add(2*time.Minute)) || gets.Load() != 2 {
					t.Fatalf("GETs=%d status=%+v", gets.Load(), s)
				}
			}
			if e.Snapshot().Running != 0 || len(h.exec.started) != 0 {
				t.Fatal("stale recovery started")
			}
		})
	}
}
