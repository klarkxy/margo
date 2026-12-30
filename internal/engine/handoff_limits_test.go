package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestHandoffDuringShortenedWatchRetry(t *testing.T) {
	for _, mode := range []string{"complete", "takeover", "partial", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			complete := mode == "complete" || mode == "takeover"
			dir := t.TempDir()
			h := newHarness(t)
			h.engine.executor = checkpointExecutor{h.exec, review.NewCheckpointStore(dir)}
			h.cfg.Watch.AutoPost = true
			h.cfg.Watch.Debounce = "1ms"
			h.cfg.Watch.JobTimeout = "8m"
			poll := func() watch.Result { return pullResult("o/r", "o", "r", openPull(1, "me", "same")) }
			h.watcher.results = []watch.Result{poll()}
			h.start()
			defer h.stop()
			h.releasePoll()
			// Advancing past debounce can charge the extra time to the first attempt.
			h.advance(time.Millisecond)
			first := h.awaitStarted()
			h.advance(6 * time.Minute)
			h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}, Usage: &state.Usage{Output: 11}})
			h.advance(policy.Backoff(1) + time.Second)
			old := h.awaitStarted()
			if old.Retry != 1 || old.JobTimeout != 6*time.Minute {
				t.Fatalf("unexpected retry: %+v", old)
			}
			h.advance(2 * time.Minute)
			// Only a durable finish may retire earlier work on this head.
			// A later writer's snapshot must outlive both engines.
			before := seedPRCheckpointAt(t, dir, "a", old.PR.String(), old.Head, h.clock.Now().Add(-time.Second))
			newer := seedPRCheckpointAt(t, dir, "b", old.PR.String(), old.Head, h.clock.Now().Add(time.Hour))
			if err := h.engine.BeginHandoff(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.exec.waitCanceled(t, old.ID)
			partial := func() ExecResult {
				d := draftFor("o", "r", 1, "same")
				d.IncompleteDirections = []string{"unfinished"}
				d.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, CompletedDirections: 1, FailedDirections: 1}
				return ExecResult{Draft: d, retryIfTime: &review.IncompleteRetryableError{FailedAgents: []string{"reviewer-d2"}, Cause: review.ErrReviewTimeout}}
			}
			result := ExecResult{Draft: draftFor("o", "r", 1, "same")}
			switch mode {
			case "partial":
				result = partial()
			case "canceled":
				// A returned draft cannot override a canceled call.
				result.Err = context.Canceled
			}
			result.Usage = &state.Usage{CacheRead: 5, Output: 7, Reasoning: 7}
			h.exec.finish(old.ID, result)
			h.stop()
			assertSingleFinishedEvent(t, h.store, old.ID)
			checkPRCheckpoint(t, dir, before, !complete)
			checkPRCheckpoint(t, dir, newer, true)
			v, ok := h.engine.Attempt(old.ID)
			if !ok || v.Usage == nil || *v.Usage != *result.Usage || len(h.publisher.posts) != 0 {
				t.Fatalf("outgoing attempt: %+v posts=%d", v, len(h.publisher.posts))
			}

			r := reopenHandoff(t, h)
			r.engine.executor = checkpointExecutor{r.exec, review.NewCheckpointStore(dir)}
			if mode == "takeover" {
				setAutoHold(r, string(policy.ReasonScanUnverified))
			}
			r.watcher.results = []watch.Result{poll()}
			r.start()
			defer r.stop()
			r.releasePoll()
			r.advance(2 * time.Millisecond)
			if got := r.engine.StatusSummary(r.clock.Now()).DayTokens; got != 23 {
				t.Fatalf("recovered token usage=%d, want 11 + 12", got)
			}
			if complete {
				if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" || v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonShutdown {
					t.Fatalf("lost completed review: %+v", v)
				}
				if mode == "takeover" {
					if err := r.engine.TakeOverDraft(r.ctx, v.DraftID, old.Head, "me"); err != nil {
						t.Fatal(err)
					}
					setAutoHold(r, "")
					decideAll(r)
					assertAbandoned(t, r, old.ID, ReasonManualTakeover)
				} else {
					select {
					case id := <-r.publisher.posts:
						if id != v.DraftID {
							t.Fatalf("published %s instead of %s", id, v.DraftID)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("successor did not publish the completed review")
					}
					r.waitPubsIdle()
				}
			} else {
				if v.Outcome != state.OutcomeInterrupted || v.ErrorClass != policy.ErrClassHandoff || v.DraftID != "" || v.Publish != nil || len(r.bookKeysDrafts(t, old.PR)) != 0 {
					t.Fatalf("old result escaped handoff: %+v", v)
				}
				next := r.awaitStarted()
				if next.ID == old.ID || next.Retry != old.Retry || next.JobTimeout != old.JobTimeout || next.Head != old.Head {
					t.Fatalf("handoff changed retry or refunded the first failure: %+v", next)
				}
				// Only the successor can settle the partial at its real deadline.
				r.advance(next.JobTimeout)
				fallback := partial()
				fallback.Usage = &state.Usage{Output: 13}
				saved := r.finishAndWait(next.ID, fallback)
				if saved.Outcome != state.OutcomeSucceeded || saved.DraftID == "" || saved.Publish == nil ||
					saved.Publish.Status != "skipped" || saved.Publish.Reason != ReasonDraftIncomplete || r.engine.StatusSummary(r.clock.Now()).DayTokens != 36 {
					t.Fatalf("lost local timeout draft or usage: %+v", saved)
				}
				if r.engine.AttemptsByDraftIDs(r.ctx, []string{saved.DraftID})[saved.DraftID].CanTakeOver {
					t.Fatal("local timeout draft entered the deferred publication queue")
				}
			}
			r.advance(2 * time.Minute)
			r.expectNoStart()
			expectNoPost(r)
			r.stop()
			r.engine.bgWG.Wait()
			checkPRCheckpoint(t, dir, before, false)
			checkPRCheckpoint(t, dir, newer, true)
		})
	}
}
