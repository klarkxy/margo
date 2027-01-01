package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestAutoPostDefersDeniedGetPR(t *testing.T) {
	for _, phase := range []string{"preflight", "wire", "scheduler", "response429", "response503", "restart503", "write503"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.GitHub.User = "me"
			h.cfg.Watch.AutoPost = true
			h.cfg.Watch.Debounce = "1ms"
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
			serverFailure := phase == "response503" || phase == "restart503"
			var reads, writes, starts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					fmt.Fprint(w, `{"login":"me"}`)
				case "GET /repos/o/r/pulls/2":
					w.Header().Set("Retry-After", "180")
					http.Error(w, "rate limited", http.StatusTooManyRequests)
				case "GET /repos/o/r/pulls/1":
					n := reads.Add(1)
					if n == 1 && serverFailure {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if n == 1 && phase == "response429" {
						w.Header().Set("Retry-After", "180")
						http.Error(w, "limited", http.StatusTooManyRequests)
						return
					}
					fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"aaa111"},"base":{"repo":{"full_name":"o/r"}},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
				case "POST /repos/o/r/pulls/1/reviews":
					writes.Add(1)
					if phase == "write503" {
						http.Error(w, "unknown", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `{"id":42,"state":"COMMENTED","submitted_at":"2025-06-01T12:03:00Z","commit_id":"aaa111","html_url":"https://example.invalid/review/42"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &gh.Client{BaseURL: server.URL, HTTP: server.Client(), User: "me"}
			if phase == "scheduler" || phase == "response429" {
				client.Scheduler = gh.NewReadSchedulerWithClock(h.clock.Now, func(delay time.Duration) <-chan time.Time {
					h.clock.Advance(delay)
					ready := make(chan time.Time, 1)
					ready <- h.clock.Now()
					return ready
				})
				defer client.Scheduler.Close()
			}
			h.engine.watcher = localReads{h.watcher, client}
			h.engine.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
			block := func() {
				ctx := gh.WithReadLimits(h.engine.readContext(h.ctx), time.Minute, h.clock.Now)
				seed := client
				if phase == "wire" {
					seed = &gh.Client{BaseURL: server.URL, HTTP: server.Client(), User: "me"}
				}
				if _, err := seed.GetPR(ctx, "o", "r", 2); err == nil {
					t.Error("expected rate limit")
				}
			}
			h.engine.publisher = RunnerPublisher{GitHub: client, Book: h.book, LoadForPost: func() (store.Config, error) {
				if starts.Add(1) == 1 && (phase == "scheduler" || phase == "wire") {
					block()
				}
				return h.cfg, nil
			}}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(2 * time.Millisecond)
			a := h.awaitStarted()
			if phase == "preflight" {
				block()
			}
			h.exec.finish(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
			wait := func(status string) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
					v, _ := h.engine.Attempt(a.ID)
					if v.Publish != nil && v.Publish.Status == status {
						return
					}
					time.Sleep(time.Millisecond)
				}
				v, _ := h.engine.Attempt(a.ID)
				t.Fatalf("publication = %+v, want %s", v.Publish, status)
			}
			if phase == "write503" {
				wait("failed")
				h.advance(5 * time.Minute)
				decideAll(h)
				if writes.Load() != 1 {
					t.Fatal("repeated uncertain write")
				}
				return
			}
			wait(PublicationDeferred)
			decideAll(h)
			var initial int32
			if phase == "response429" || serverFailure {
				initial = 1
			}
			if reads.Load() != initial || writes.Load() != 0 || phase == "preflight" && starts.Load() != 0 {
				t.Fatalf("during cooldown: starts=%d reads=%d writes=%d", starts.Load(), reads.Load(), writes.Load())
			}
			if phase == "restart503" {
				h.stop()
				prior := h.engine
				restarted, err := New(Options{Store: h.store, Book: h.book, Watcher: prior.watcher, Executor: h.exec, Publisher: prior.publisher, LoadConfig: prior.loadConfig, Clock: h.clock})
				if err != nil {
					t.Fatal(err)
				}
				h.ctx, h.cancel = context.WithCancel(t.Context())
				h.stopped = false
				h.engine = restarted
				h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
				h.start()
				h.releasePoll()
			}
			delay := 3 * time.Minute
			if serverFailure {
				delay = time.Minute
			}
			h.advance(delay - time.Nanosecond)
			decideAll(h)
			if reads.Load() != initial || writes.Load() != 0 {
				t.Fatalf("early retry reads=%d writes=%d", reads.Load(), writes.Load())
			}
			h.advance(time.Nanosecond)
			wait("posted")
			decideAll(h)
			if reads.Load() != initial+1 || writes.Load() != 1 {
				t.Fatalf("after recovery: reads=%d writes=%d", reads.Load(), writes.Load())
			}
		})
	}
}
