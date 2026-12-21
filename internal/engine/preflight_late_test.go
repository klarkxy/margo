package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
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
	for _, change := range []string{"retarget", "base-sha", "title", "title-newer-detail", "reviewer-order", "reviewer-change", "unchanged", "draft", "cancel", "head", "config", "pause-resume"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.Debounce = "1ms"
			next := "aaa111"
			if change == "head" {
				next = "bbb222"
			}
			initial := openPull(1, "me", "aaa111")
			initial.BaseRef, initial.BaseSHA = "main", "old-base"
			initial.ReviewersKnown = true
			initial.RequestedReviewers = []string{"amy", "bob"}
			observed := initial
			observed.HeadSHA = next
			switch change {
			case "retarget":
				observed.BaseRef, observed.BaseSHA = "release", "new-base"
			case "base-sha":
				observed.BaseSHA = "new-base"
			case "title-newer-detail":
				observed.Title = "title-1"
			case "title":
				observed.Title = "edited title"
			case "reviewer-order":
				observed.RequestedReviewers = []string{"bob", "amy"}
			case "reviewer-change":
				observed.RequestedReviewers = []string{"bob"}
			}
			observed.Draft = change == "draft"
			h.watcher.results = []watch.Result{
				pullResult("o/r", "o", "r", initial),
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
				ref, base := observed.BaseRef, observed.BaseSHA
				if reads.Add(1) == 1 {
					close(started)
					<-release
					head, title = initial.HeadSHA, initial.Title
					ref, base = initial.BaseRef, initial.BaseSHA
					if change == "title-newer-detail" {
						title = "title-2"
					}
				} else {
					<-fresh
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","title":%q,"head":{"sha":%q},"user":{"login":"me"},"author_association":"MEMBER","base":{"repo":{"full_name":"o/r"},"ref":%q,"sha":%q}}`, title, head, ref, base)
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
			case "head", "draft", "unchanged", "title", "title-newer-detail", "retarget", "base-sha", "reviewer-order", "reviewer-change":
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
			if change == "unchanged" || change == "title" || change == "title-newer-detail" || change == "reviewer-order" {
				allowFresh()
				a := h.awaitStarted()
				h.finishAndWait(a.ID, successResult(next))
				if a.Preflight == nil {
					t.Fatal("missing detail")
				}
				prompt := review.BuildCommon(&source.ReviewInput{Mode: source.ModePR, Diff: &diff.Set{}, PR: &source.PRRef{Title: a.Preflight.Title}}, "en")
				wantTitle := observed.Title
				if change == "title-newer-detail" {
					wantTitle = "title-2"
				}
				if !strings.Contains(prompt.Change, "Title: "+wantTitle+"\n") {
					t.Errorf("prompt title = %q, want %q", a.Preflight.Title, wantTitle)
				}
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
			if a.Head != next || a.Preflight == nil || a.Preflight.HeadSHA != next || a.Preflight.Title != "fresh" || a.Preflight.BaseRef != observed.BaseRef || a.Preflight.BaseSHA != observed.BaseSHA || reads.Load() != 2 {
				t.Fatalf("attempt head %q, preflight %+v, want fresh %s", a.Head, a.Preflight, next)
			}
			h.finishAndWait(a.ID, successResult(next))
		})
	}
}
