package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

type lateExecutor struct {
	*fakeExecutor
	client *gh.Client
}

func (x lateExecutor) PreflightClient() *gh.Client { return x.client }

type lateTransport struct{ http.RoundTripper }

// Deliver success even if the engine cancels the read while the handler waits.
func (tr lateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return tr.RoundTripper.RoundTrip(r.WithContext(context.WithoutCancel(r.Context())))
}

func TestLatePreflightSuccess(t *testing.T) {
	for _, change := range []string{"unchanged", "draft", "cancel", "head", "config", "pause-resume"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "1ms"
			next := "aaa111"
			if change == "head" {
				next = "bbb222"
			}
			observed := openPull(1, "me", next)
			observed.Draft = change == "draft"
			h.watcher.results = []watch.Result{
				pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
				pullResult("o/r", "o", "r", observed),
			}
			started := make(chan struct{})
			release := make(chan struct{})
			fresh := make(chan struct{})
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/o/r/pulls/1" {
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
					return
				}
				head, title := next, "fresh"
				if reads.Add(1) == 1 {
					close(started)
					<-release
					head, title = "aaa111", "stale"
				} else {
					<-fresh
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","title":%q,"head":{"sha":%q},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/r"}}}`, title, head)
			}))
			defer srv.Close()
			unblock := sync.OnceFunc(func() { close(release) })
			allowFresh := sync.OnceFunc(func() { close(fresh) })
			defer unblock()
			defer allowFresh()
			httpClient := srv.Client()
			httpClient.Transport = lateTransport{httpClient.Transport}
			client := &gh.Client{BaseURL: srv.URL, HTTP: httpClient}
			h.engine.watcher = localReads{h.watcher, client}
			h.engine.executor = lateExecutor{h.exec, client}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(time.Millisecond)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("preflight did not start")
			}
			assertNoClaim(t, h)
			key := state.NewPRKey("o", "r", 1)
			var done <-chan struct{}
			if err := h.engine.call(h.ctx, func() error {
				done = h.engine.prs[key].detail.done
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "cancel":
				if err := h.engine.Cancel(h.ctx, key); err != nil {
					t.Fatal(err)
				}
			case "head", "draft", "unchanged":
				h.advance(10 * time.Minute)
				h.releasePoll()
			case "config":
				h.cfg.Concurrency = 1
				h.engine.ConfigChanged()
				h.barrier()
			case "pause-resume":
				if err := h.engine.SetPaused(h.ctx, true); err != nil {
					t.Fatal(err)
				}
				if err := h.engine.SetPaused(h.ctx, false); err != nil {
					t.Fatal(err)
				}
				h.releasePoll()
			}
			unblock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("late preflight was not processed")
			}
			if change == "unchanged" {
				allowFresh()
				a := h.awaitStarted()
				h.finishAndWait(a.ID, successResult(next))
				if reads.Load() != 1 || len(h.engine.Attempts("", 10)) != 1 {
					t.Fatalf("detail GETs=%d attempts=%d, want 1 each", reads.Load(), len(h.engine.Attempts("", 10)))
				}
				return
			}
			assertNoClaim(t, h)
			if change == "draft" || change == "cancel" {
				return
			}
			allowFresh()
			h.advance(time.Second)
			a := h.awaitStarted()
			if a.Head != next || a.Preflight == nil || a.Preflight.HeadSHA != next || a.Preflight.Title != "fresh" {
				t.Fatalf("attempt head %q, preflight %+v, want fresh %s", a.Head, a.Preflight, next)
			}
			h.finishAndWait(a.ID, successResult(next))
		})
	}
}
