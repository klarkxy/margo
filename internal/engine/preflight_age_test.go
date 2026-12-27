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
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestPreflightResponseAge(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int32
	}{{"slow-response", 1}, {"actor-queue", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			_, base, head := setupEngineCheckpointRepo(t)
			h.cfg.Model = "fake"
			h.cfg.MaxLines = 1
			h.cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
			h.cfg.Watch.Debounce = "1ms"
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(9, "me", head))}
			var gets atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/9":
					if gets.Add(1) == 1 {
						close(started)
						<-release
					}
					fmt.Fprintf(w, `{"number":9,"state":"open","user":{"login":"me"},"author_association":"MEMBER","base":{"ref":"main","sha":%q,"repo":{"full_name":"o/r"}},"head":{"sha":%q}}`, base, head)
				case r.Method == "POST" && r.URL.Path == "/graphql":
					fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
			h.engine.executor = RunnerExecutor{GitHub: client, Book: h.book}
			// A canceled Git subprocess can outlive the fake executor's 100ms
			// grace. Drain its worktree cleanup before restoring the user dirs.
			h.engine.shutdownGrace = 5 * time.Second
			h.start()
			defer h.stop()
			defer unblock()
			h.releasePoll()
			h.advance(time.Millisecond)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("missing preflight")
			}
			// Runner checks real elapsed time, independent of the scheduling clock.
			if tc.name == "slow-response" {
				time.Sleep(6 * time.Second)
				unblock()
			} else {
				if err := h.engine.call(h.ctx, func() error {
					unblock()
					deadline := time.Now().Add(5 * time.Second)
					for len(h.engine.events) == 0 {
						if time.Now().After(deadline) {
							return fmt.Errorf("detail callback not queued")
						}
						time.Sleep(time.Millisecond)
					}
					time.Sleep(6 * time.Second)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			// Use the existing start window for the whole attempt. The PR age
			// is checked before Git prepares and removes the local worktree.
			var v AttemptView
			waitUntil(t, 20*time.Second, "preflight attempt to finish its size check", func() bool {
				attempts := h.engine.Attempts("", 2)
				if len(attempts) == 0 {
					return false
				}
				v = attempts[0]
				return v.Outcome != ""
			})
			if v.ErrorClass != policy.ErrClassTooLarge {
				t.Fatalf("expected size check, got %+v", v)
			}
			q := &prepareQueue{harness: h}
			q.checkStarts(1)
			if got := gets.Load(); got != tc.want {
				t.Fatalf("detail GETs=%d, want %d", got, tc.want)
			}
		})
	}
}
