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
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestRuntimeAutoPostReceipt(t *testing.T) {
	for _, labels := range []bool{false, true} {
		t.Run(fmt.Sprintf("labels=%t", labels), func(t *testing.T) { testRuntimeAutoPostReceipt(t, labels) })
	}
}

func testRuntimeAutoPostReceipt(t *testing.T, labels bool) {
	h := newHarness(t)
	if labels {
		h.cfg.Labels = store.LabelsConfig{Approved: "approved", NeedsDecision: "needs-decision"}
	}
	h.cfg.GitHub.User = "me"
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	var writes, lists, labelDeletes atomic.Int32
	var marker atomic.Value
	marker.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			fmt.Fprint(w, `{"login":"me","id":7}`)
		case "GET /repos/o/r/pulls/1":
			fmt.Fprint(w, `{"number":1,"state":"open","head":{"sha":"aaa111"},"base":{"repo":{"full_name":"o/r"}},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
		case "POST /repos/o/r/pulls/1/reviews":
			writes.Add(1)
			http.Error(w, "response lost", 503)
		case "GET /repos/o/r/pulls/1/reviews":
			lists.Add(1)
			if body := marker.Load().(string); body != "" {
				fmt.Fprintf(w, `[{"id":42,"body":%q,"commit_id":"aaa111","state":"COMMENTED","submitted_at":"2025-06-01T12:00:01Z","user":{"login":"me","id":7}}]`, body)
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "DELETE /repos/o/r/issues/1/labels/needs-decision":
			labelDeletes.Add(1)
			fmt.Fprint(w, `[]`)
		case "GET /repos/o/r/labels", "GET /repos/o/r/issues/1/labels", "POST /repos/o/r/issues/1/labels":
			if !labels || marker.Load().(string) == "" {
				t.Error("premature label sync")
			}
			fmt.Fprint(w, `[{"name":"approved"},{"name":"needs-decision"}]`)
		case "GET /repos/o/r/pulls/1/reviews/42/comments":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	h.engine.publisher = RunnerPublisher{
		Book: h.book, Now: h.clock.Now,
		GitHub:      &gh.Client{BaseURL: server.URL, HTTP: server.Client(), User: "me"},
		LoadForPost: func() (store.Config, error) { return h.cfg, nil },
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a := h.awaitStarted()
	h.exec.finish(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if v, _ := h.engine.Attempt(a.ID); v.Publish != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	h.waitPubsIdle()
	v, _ := h.engine.Attempt(a.ID)
	if v.Publish == nil || !v.Publish.Reconcile || writes.Load() != 1 {
		t.Fatalf("initial result %+v, writes %d", v.Publish, writes.Load())
	}
	pending := func() string {
		t.Helper()
		d, err := h.book.LoadDraft(v.DraftID)
		if err != nil || d.PublishIntent == nil || d.PublishIntent.RejectedWithoutReview || d.Posted != nil {
			t.Fatalf("unverified receipt changed draft %+v, err %v", d, err)
		}
		return d.PublishIntent.ID
	}
	id := pending()
	h.advance(runner.AmbiguousPublishGrace + time.Minute)
	h.waitPubsIdle()
	if lists.Load() != 1 || pending() != id {
		t.Fatalf("after grace: lists %d", lists.Load())
	}
	h.advance(2*firstReceiptDelay - time.Nanosecond)
	h.waitPubsIdle()
	if lists.Load() != 1 {
		t.Fatal("receipt retried early")
	}
	marker.Store(sink.PublishPartMarker(id))
	h.advance(time.Nanosecond)
	h.waitPubsIdle()
	if pending() != id || lists.Load() < 2 || writes.Load() != 1 {
		t.Fatalf("partial receipt: lists %d, writes %d", lists.Load(), writes.Load())
	}
	if labelDeletes.Load() != 0 {
		t.Fatal("changed labels before confirming the primary")
	}
	marker.Store(sink.PublishMarker(id))
	h.advance(4 * firstReceiptDelay)
	h.waitPubsIdle()
	v, _ = h.engine.Attempt(a.ID)
	if v.Publish == nil || v.Publish.Status != "posted" || v.Publish.ReviewID != 42 || v.Publish.Reconcile {
		t.Fatalf("late receipt: %+v", v.Publish)
	}
	if labels && labelDeletes.Load() != 1 {
		t.Fatalf("label deletes = %d", labelDeletes.Load())
	}
	before := lists.Load()
	h.advance(time.Hour)
	h.waitPubsIdle()
	if lists.Load() != before || writes.Load() != 1 || len(h.book.PendingIntents()) != 0 {
		t.Fatalf("after completion: lists %d, writes %d", lists.Load(), writes.Load())
	}
}

func (p *fakePublisher) reconcileReceipt(ctx context.Context, draftID, intentID string) error {
	return p.Reconcile(ctx, draftID, intentID)
}

func TestRuntimeReceiptBackoffAndStop(t *testing.T) {
	h := newHarness(t)
	h.start()
	defer h.stop()
	h.awaitPollStarted()
	d := draftFor("o", "r", 1, "aaa111")
	if err := h.book.SaveDraft(d); err != nil {
		t.Fatal(err)
	}
	_, token, err := h.book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := h.book.BeginPublish(d.ID, token, store.PublishIntent{StartedAt: h.clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 11; i++ {
		delay, err := callActor(h.engine, h.ctx, func() (time.Duration, error) {
			e := h.engine
			e.queueAutoReceipt(d.ID)
			e.queueAutoReceipt(d.ID)
			e.resumeReconciles()
			if len(e.reconciles) != 1 || e.inFlightPubs != 0 || e.reconciling {
				return 0, fmt.Errorf("queued %d jobs with %d active publishers", len(e.reconciles), e.inFlightPubs)
			}
			return e.reconciles[0].notBefore.Sub(h.clock.Now()), nil
		})
		if err != nil || delay != min(firstReceiptDelay<<i, maxReceiptDelay) {
			t.Fatalf("retry %d: delay %s, err %v", i, delay, err)
		}
		h.advance(delay)
		h.waitPubsIdle()
		select {
		case got := <-h.publisher.reconciles:
			if got != d.ID+"/"+intent.ID {
				t.Fatalf("unexpected intent %q", got)
			}
		default:
			t.Fatal("missing receipt check")
		}
	}
	if err := h.engine.BeginStop(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.stop()
	h.clock.Advance(time.Hour)
	if len(h.publisher.reconciles) != 0 || len(h.publisher.posts) != 0 || len(h.book.PendingIntents()) != 1 {
		t.Fatal("shutdown retried or discarded a pending publication")
	}
}
