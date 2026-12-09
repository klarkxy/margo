package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func draftFor(owner, repo string, number int, head string) *store.Draft {
	return &store.Draft{Owner: owner, Repo: repo, Number: number, HeadSHA: head, Title: "review"}
}

// TestDebounceRunDraftAndAutoPost covers: first observation waits out the
// debounce, the attempt runs, the draft is saved, and exactly one auto-post
// with a published event follows.
func TestDebounceRunDraftAndAutoPost(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	// Fresh head: debounced, nothing runs.
	h.expectNoStart()
	snap := h.engine.Snapshot()
	if len(snap.PRs) != 1 || snap.PRs[0].Reason != policy.ReasonDebounce {
		t.Fatalf("after first poll: %+v", snap.PRs)
	}
	// Advance past the debounce; the timer re-decides and the attempt starts.
	h.advance(5*time.Minute + time.Second)
	attempt := h.awaitStarted()
	if attempt.Head != "aaa111" || attempt.Trigger != policy.TriggerWatch || attempt.Retry != 0 {
		t.Fatalf("attempt: %+v", attempt)
	}
	h.finishAndWait(attempt.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	// Draft saved.
	drafts := h.bookKeysDrafts(t, state.NewPRKey("o", "r", 1))
	if len(drafts) != 1 {
		v, _ := h.engine.Attempt(attempt.ID)
		t.Fatalf("drafts = %d, want 1 (outcome=%q class=%q err=%q)", len(drafts), v.Outcome, v.ErrorClass, v.Error)
	}
	// Auto-post fired once.
	select {
	case draftID := <-h.publisher.posts:
		if draftID != drafts[0].ID {
			t.Fatalf("posted %q, want %q", draftID, drafts[0].ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no auto-post")
	}
	h.barrier()
	// The published event is attached to the attempt.
	view, ok := h.engine.Attempt(attempt.ID)
	if !ok || view.Outcome != state.OutcomeSucceeded {
		t.Fatalf("attempt view: %+v", view)
	}
	h.barrier()
	view, _ = h.engine.Attempt(attempt.ID)
	if view.Publish == nil || view.Publish.Status != "posted" || view.Publish.ReviewID != 42 {
		t.Fatalf("publish: %+v", view.Publish)
	}
	// No second auto-post on later polls.
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("second auto-post %q", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func (h *harness) bookKeysDrafts(t *testing.T, key state.PRKey) []store.Draft {
	t.Helper()
	summaries, err := h.book.ListDraftSummaries(100, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Draft
	for _, s := range summaries {
		d, err := h.book.LoadDraft(s.ID)
		if err == nil && d.Owner == key.Owner && d.Repo == key.Repo && d.Number == key.Number {
			out = append(out, d)
		}
	}
	return out
}

// TestNewHeadSupersedesRunning: a new head while running cancels the attempt
// as superseded and starts a fresh one after the debounce.
func TestNewHeadSupersedesRunning(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms" // run immediately after each poll
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r", openPull(1, "me", "bbb222")),
		pullResult("o/r", "o", "r", openPull(1, "me", "bbb222")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	// New head arrives while the first attempt is running.
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.barrier()
	// The first attempt is canceled; releasing it yields a superseded outcome.
	view := h.finishAndWait(first.ID, ExecResult{Err: errors.New("canceled")})
	if view.Outcome != state.OutcomeSuperseded {
		t.Fatalf("first outcome = %q, want superseded", view.Outcome)
	}
	// A new attempt starts on the new head.
	second := h.awaitStarted()
	if second.Head != "bbb222" {
		t.Fatalf("second head = %q", second.Head)
	}
	h.exec.finish(second.ID, ExecResult{Draft: draftFor("o", "r", 1, "bbb222")})
	h.barrier()
}

// TestClosedWhileRunning: closing the PR stops the attempt, stales drafts
// and clears the request.
func TestClosedWhileRunning(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	key := state.NewPRKey("o", "r", 1)
	if err := h.book.SetRequest(key, state.Request{RequestedAt: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r"), // missing from the open list: closed
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	attempt := h.awaitStarted()
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.barrier()
	view := h.finishAndWait(attempt.ID, ExecResult{Err: errors.New("canceled")})
	if view.Outcome != state.OutcomeStopped {
		t.Fatalf("outcome = %q, want stopped", view.Outcome)
	}
	if req := h.book.Request(key); req != nil {
		t.Fatalf("request not cleared: %+v", req)
	}
	snap := h.engine.Snapshot()
	if len(snap.PRs) != 1 || snap.PRs[0].State != "closed" || snap.PRs[0].Reason != policy.ReasonClosed {
		t.Fatalf("pr view: %+v", snap.PRs)
	}
}

// TestManualPreemptsWatch: a manual request supersedes a running watch
// attempt, runs as manual, clears the request and is not auto-posted.
func TestManualPreemptsWatch(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	watchAttempt := h.awaitStarted()
	if watchAttempt.Trigger != policy.TriggerWatch {
		t.Fatalf("first trigger = %q", watchAttempt.Trigger)
	}
	key := state.NewPRKey("o", "r", 1)
	id, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "m"}, "api")
	if err != nil {
		t.Fatal(err)
	}
	// The manual attempt preempts immediately (concurrency is free: the watch
	// attempt is still finishing, but the manual one only starts once a slot
	// is free or immediately since the watch attempt is canceled).
	h.exec.finish(watchAttempt.ID, ExecResult{Err: errors.New("canceled")})
	h.barrier()
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("second trigger = %q", manual.Trigger)
	}
	if id != "" && id != manual.ID {
		t.Fatalf("request returned %q, started %q", id, manual.ID)
	}
	h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	if req := h.book.Request(key); req != nil {
		t.Fatal("request not cleared after terminal manual attempt")
	}
	select {
	case draftID := <-h.publisher.posts:
		t.Fatalf("manual attempt auto-posted %q", draftID)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestTransientRetryAndQuota: a transient failure retries once after the
// backoff and the retry counts as a watch start.
func TestTransientRetryAndQuota(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	view := h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 500}})
	if view.Outcome != state.OutcomeFailed || view.ErrorClass != policy.ErrClassProviderTransient {
		t.Fatalf("outcome=%q class=%q", view.Outcome, view.ErrorClass)
	}
	snap := h.engine.Snapshot()
	if snap.PRs[0].Reason != policy.ReasonRetryBackoff {
		t.Fatalf("reason = %q", snap.PRs[0].Reason)
	}
	// Retry 1 after 1 minute backoff.
	h.advance(time.Minute + time.Second)
	retry := h.awaitStarted()
	if retry.Retry != 1 || retry.Trigger != policy.TriggerWatch {
		t.Fatalf("retry: %+v", retry)
	}
	h.exec.finish(retry.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestConcurrencyLimitAndOrdering: at most cfg.Concurrency attempts run;
// manual goes before watch.
func TestConcurrencyLimitAndOrdering(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency = 1
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	h.expectNoStart()
	// Manual request on the second PR preempts the ordering.
	key2 := state.NewPRKey("o", "r2", 2)
	if _, err := h.engine.Request(h.ctx, key2, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	h.exec.finish(first.ID, ExecResult{Draft: draftFor("o", "r1", 1, "h1")})
	h.barrier()
	second := h.awaitStarted()
	if second.PR != key2 || second.Trigger != policy.TriggerManual {
		t.Fatalf("manual did not win ordering: %+v", second)
	}
	h.exec.finish(second.ID, ExecResult{Draft: draftFor("o", "r2", 2, "h2")})
	h.barrier()
}

// TestRestartRecovery: a started event without a finished one is completed
// as interrupted at startup and the PR runs again.
func TestRestartRecovery(t *testing.T) {
	h := newHarness(t)
	// Seed an unfinished attempt in the log.
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: "0000000000001aaaa", At: h.clock.Now().Add(-time.Hour),
		PR: "o/r#1", Head: "aaa111", Trigger: "watch",
	}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	attempt := h.awaitStarted()
	if attempt.Head != "aaa111" {
		t.Fatalf("re-run head = %q", attempt.Head)
	}
	view, ok := h.engine.Attempt("0000000000001aaaa")
	if !ok || view.Outcome != state.OutcomeInterrupted {
		t.Fatalf("recovered view: %+v ok=%v", view, ok)
	}
	h.exec.finish(attempt.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestBreakerBlocksWatchNotManual: three provider_transient failures open the
// breaker; watch waits but manual still runs.
func TestBreakerBlocksWatchNotManual(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	// Three transient failures with instant retries.
	for i := range 3 {
		attempt := h.awaitStarted()
		h.finishAndWait(attempt.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 500}})
		if i < 2 {
			// skip the backoff
			h.advance(4 * time.Minute)
		}
	}
	// Retry 3 would be due after 4 minutes, but the breaker is open for 5.
	h.advance(4*time.Minute + 30*time.Second)
	h.expectNoStart()
	snap := h.engine.Snapshot()
	if snap.PRs[0].Reason != policy.ReasonBreakerOpen {
		t.Fatalf("reason = %q, want breaker_open", snap.PRs[0].Reason)
	}
	// Manual still runs despite the open breaker.
	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	h.exec.finish(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestPausedHoldsWatchRunsManual: paused holds watch work but manual work
// still runs.
func TestPausedHoldsWatchRunsManual(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	if err := h.engine.SetPaused(h.ctx, true); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Minute)
	h.expectNoStart()
	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	h.exec.finish(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestNeedChecksFetchesOnce: with wait_for_checks the engine fetches checks
// once and runs after they pass.
func TestNeedChecksFetchesOnce(t *testing.T) {
	h := newHarness(t)
	yesChecks := true
	h.cfg.Watch.WaitForChecks = &yesChecks
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksState = gh.ChecksPassed
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	h.barrier()
	h.barrier()
	attempt := h.awaitStarted()
	if calls := h.watcher.checksCallCount(); calls != 1 {
		t.Fatalf("checks calls = %d, want 1", calls)
	}
	h.exec.finish(attempt.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestWallTimeout: hitting the job timeout records timed_out.
func TestWallTimeout(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.JobTimeout = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	attempt := h.awaitStarted()
	// The wall clock timeout is real time; release after it fired.
	time.Sleep(50 * time.Millisecond)
	view := h.finishAndWait(attempt.ID, ExecResult{Err: errors.New("context deadline exceeded")})
	if view.Outcome != state.OutcomeTimedOut || view.ErrorClass != policy.ErrClassTimeout {
		t.Fatalf("outcome=%q class=%q", view.Outcome, view.ErrorClass)
	}
}

// TestSnapshotCopyOnWrite: unchanged PRs keep their *PRView pointer across
// snapshot versions.
func TestSnapshotCopyOnWrite(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	before := h.engine.Snapshot()
	if len(before.PRs) != 2 {
		t.Fatalf("prs = %d", len(before.PRs))
	}
	// Touch only the first PR with a manual request.
	key1 := state.NewPRKey("o", "r1", 1)
	if _, err := h.engine.Request(h.ctx, key1, state.ReviewParams{}, "api"); err != nil {
		t.Fatal(err)
	}
	h.barrier()
	after := h.engine.Snapshot()
	if after.Version <= before.Version {
		t.Fatal("version did not advance")
	}
	var b1, b2, a1, a2 *PRView
	for _, pv := range before.PRs {
		if pv.Key == key1 {
			b1 = pv
		} else {
			b2 = pv
		}
	}
	for _, pv := range after.PRs {
		if pv.Key == key1 {
			a1 = pv
		} else {
			a2 = pv
		}
	}
	if b2 != a2 {
		t.Fatal("unchanged PR view pointer changed")
	}
	if b1 == a1 {
		t.Fatal("changed PR kept its view pointer")
	}
	first := h.awaitStarted()
	h.exec.finish(first.ID, ExecResult{Draft: draftFor("o", "r1", 1, "h1")})
	h.barrier()
	second := h.awaitStarted()
	h.exec.finish(second.ID, ExecResult{Draft: draftFor("o", "r2", 2, "h2")})
	h.barrier()
}

// TestStartupReconcile: pending publish intents are reconciled at startup.
func TestStartupReconcile(t *testing.T) {
	h := newHarness(t)
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	// Claim and begin a publish to create a pending intent.
	claimed, token, err := h.book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.book.BeginPublish(claimed.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	h.start()
	defer h.stop()
	select {
	case got := <-h.publisher.reconciles:
		if got == "" {
			t.Fatal("empty reconcile key")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no startup reconcile")
	}
	h.releasePoll()
	h.advance(2 * time.Millisecond)
}

// TestShutdownInterruptsAndSaves: shutdown cancels running attempts with
// interrupted outcome; a successful result that finished is still saved.
func TestShutdownInterruptsAndSaves(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Concurrency = 2
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
		}},
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	a1 := h.awaitStarted()
	a2 := h.awaitStarted()
	h.cancel()
	// Wait until shutdown has canceled both attempts before finishing them.
	h.exec.waitCanceled(t, a1.ID)
	h.exec.waitCanceled(t, a2.ID)
	// Both attempts observe cancellation; one finishes successfully, the
	// other errors out.
	h.exec.finish(a1.ID, ExecResult{Draft: draftFor("o", "r1", 1, "h1")})
	h.exec.finish(a2.ID, ExecResult{Err: errors.New("canceled")})
	select {
	case <-h.done:
		h.stopped = true
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not shut down")
	}
	v1, _ := h.engine.Attempt(a1.ID)
	v2, _ := h.engine.Attempt(a2.ID)
	if v1.Outcome != state.OutcomeSucceeded {
		t.Fatalf("successful shutdown finish = %q, want succeeded", v1.Outcome)
	}
	if v2.Outcome != state.OutcomeInterrupted {
		t.Fatalf("error shutdown finish = %q, want interrupted", v2.Outcome)
	}
}

// TestRequestReturnsAttemptID checks the immediate-start reply of Request.
func TestRequestReturnsAttemptID(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	key := state.NewPRKey("o", "r", 1)
	id, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api")
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("request did not return the started attempt id")
	}
	attempt := h.awaitStarted()
	if attempt.ID != id {
		t.Fatalf("returned %q, started %q", id, attempt.ID)
	}
	h.exec.finish(id, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	h.barrier()
}

// TestRestartClosesDocOnlyPR: a PR known only from its doc (never observed,
// e.g. it closed while margo was down) is closed when missing from the open
// list; its open drafts go stale and no attempt starts for it.
func TestRestartClosesDocOnlyPR(t *testing.T) {
	h := newHarness(t)
	draft := store.Draft{Owner: "o", Repo: "r", Number: 5, HeadSHA: "old555"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(6, "me", "aaa666")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.barrier()
	loaded, err := h.book.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftStale {
		t.Fatalf("draft status = %q, want stale", loaded.Status)
	}
	snap := h.engine.Snapshot()
	var view5 *PRView
	for _, pv := range snap.PRs {
		if pv.Key.Number == 5 {
			view5 = pv
		}
	}
	if view5 == nil || view5.State != "closed" {
		t.Fatalf("pr5 view: %+v", view5)
	}
	// Only #6 may run; nothing starts for the closed #5.
	h.advance(2 * time.Millisecond)
	attempt := h.awaitStarted()
	if attempt.PR.Number != 6 {
		t.Fatalf("attempt for %+v, want PR #6", attempt.PR)
	}
	h.finishAndWait(attempt.ID, ExecResult{Draft: draftFor("o", "r", 6, "aaa666")})
}

// TestVanishedCloseFailureHeld: when closing a vanished repo's PR fails in
// durable state, the failure is reported to ReconcileDone so the watcher
// keeps the repo held.
func TestVanishedCloseFailureHeld(t *testing.T) {
	h := newHarness(t)
	draft := store.Draft{Owner: "o", Repo: "r", Number: 5, HeadSHA: "old555"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	// Corrupt the doc: replace the file with a directory so SavePR fails.
	files, err := filepath.Glob(filepath.Join(h.dir, "prs", "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("prs files: %v %v", files, err)
	}
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files[0], 0o700); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Vanished: []string{"o/r"}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.barrier()
	h.watcher.mu.Lock()
	n := len(h.watcher.reconcileFailed)
	var failed map[string]error
	if n > 0 {
		failed = h.watcher.reconcileFailed[0]
	}
	h.watcher.mu.Unlock()
	if n == 0 || failed["o/r"] == nil {
		t.Fatalf("reconcile failed captures: %v", failed)
	}
}

// TestShutdownReleasesInFlightGoroutines: shutdown with a checks fetch and
// an auto-post in flight completes; releasing them afterwards does not hang
// because send drops events once the loop exited.
func TestShutdownReleasesInFlightGoroutines(t *testing.T) {
	h := newHarness(t)
	yesChecks := true
	h.cfg.Watch.WaitForChecks = &yesChecks
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.checksGate = make(chan struct{})
	h.watcher.checksGateSHA = "aaa111"
	h.publisher.postGate = make(chan struct{})
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"), openPull(2, "me", "bbb222")),
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	// The checks fetch for PR #1 is in flight and blocked.
	select {
	case <-h.watcher.checksStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("checks fetch did not start")
	}
	// PR #2's checks pass: the watch attempt runs and its success blocks in
	// auto-post.
	attempt := h.awaitStarted()
	if attempt.PR.Number != 2 {
		t.Fatalf("attempt for PR #%d, want #2", attempt.PR.Number)
	}
	h.exec.finish(attempt.ID, ExecResult{Draft: draftFor("o", "r", 2, "bbb222")})
	select {
	case <-h.publisher.posts:
	case <-time.After(3 * time.Second):
		t.Fatal("auto-post did not start")
	}
	// Shut down while both goroutines are blocked.
	h.cancel()
	select {
	case <-h.done:
		h.stopped = true
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not shut down with in-flight goroutines")
	}
	// Releasing them now must not hang: send drops the events.
	close(h.watcher.checksGate)
	close(h.publisher.postGate)
	// send after shutdown returns immediately.
	done := make(chan struct{})
	go func() {
		h.engine.send(func() {})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("send blocked after shutdown")
	}
}

func TestQuotaNotBypassedAcrossConcurrentReadyPRs(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 2
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.Limits.PerHour = 1
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r", Owner: "o", RepoName: "r", Pulls: []gh.Pull{
				openPull(1, "me", "aaa111"),
				openPull(2, "me", "bbb222"),
			}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	first := h.awaitStarted()
	h.expectNoStart()

	// The remaining PR must have transitioned to quota_hour with a future timer.
	snap := h.engine.Snapshot()
	var other *PRView
	for _, pv := range snap.PRs {
		if pv.Key != first.PR {
			other = pv
		}
	}
	if other == nil || other.Reason != policy.ReasonQuotaHour || other.At.IsZero() {
		t.Fatalf("second PR view = %+v, want quota_hour with scheduled timer", other)
	}

	h.finishAndWait(first.ID, ExecResult{Draft: draftFor("o", "r", first.PR.Number, first.Head)})
	h.expectNoStart()

	// Advancing past the 1h quota window fires the timer and starts the second PR.
	h.advance(time.Hour + time.Second)
	second := h.awaitStarted()
	if second.PR != other.Key {
		t.Fatalf("second attempt PR = %v, want %v", second.PR, other.Key)
	}
	h.finishAndWait(second.ID, ExecResult{Draft: draftFor("o", "r", second.PR.Number, second.Head)})
}

func TestBreakerOpenReDecidesOtherReadyPRs(t *testing.T) {
	h := newHarness(t)
	h.cfg.Concurrency = 1
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		{Me: "me", Outcome: &watch.PollOutcome{}, Repos: []watch.RepoPulls{
			{Repo: "o/r1", Owner: "o", RepoName: "r1", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
			{Repo: "o/r2", Owner: "o", RepoName: "r2", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			{Repo: "o/r3", Owner: "o", RepoName: "r3", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			{Repo: "o/r4", Owner: "o", RepoName: "r4", Pulls: []gh.Pull{openPull(4, "me", "h4")}},
		}},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	// Open the breaker with 3 provider_transient failures across 3 distinct PRs.
	for range 3 {
		a := h.awaitStarted()
		h.finishAndWait(a.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 500}})
	}
	// Breaker is now open; the 4th ready PR must transition to breaker_open and NOT start.
	h.expectNoStart()
	snap := h.engine.Snapshot()
	foundBreakerOpen := false
	for _, pv := range snap.PRs {
		if pv.Reason == policy.ReasonBreakerOpen {
			foundBreakerOpen = true
		}
		if pv.Reason != policy.ReasonBreakerOpen && pv.Reason != policy.ReasonRetryBackoff {
			t.Fatalf("PR %s reason = %q, want breaker_open or retry_backoff", pv.Key, pv.Reason)
		}
	}
	if !foundBreakerOpen {
		t.Fatalf("expected 4th ready PR to transition to breaker_open: %+v", snap.PRs)
	}
	// Advancing past cooldown lets waiting PRs resume.
	h.advance(5*time.Minute + time.Second)
	resumed := h.awaitStarted()
	h.finishAndWait(resumed.ID, ExecResult{Draft: draftFor(resumed.PR.Owner, resumed.PR.Repo, resumed.PR.Number, resumed.Head)})
}

func TestCancelWatchDoesNotRespawnUntilNewHeadOrManual(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
		pullResult("o/r", "o", "r", openPull(1, "me", "bbb222")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	watchAttempt := h.awaitStarted()
	key := state.NewPRKey("o", "r", 1)
	if err := h.engine.Cancel(h.ctx, key); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, watchAttempt.ID)
	view := h.finishAndWait(watchAttempt.ID, ExecResult{Err: errors.New("canceled")})
	if view.Outcome != state.OutcomeStopped {
		t.Fatalf("canceled watch outcome = %q, want stopped", view.Outcome)
	}
	h.expectNoStart()
	snap := h.engine.Snapshot()
	if len(snap.PRs) != 1 || snap.PRs[0].Action != policy.ActionIdle || snap.PRs[0].Reason != policy.ReasonCanceled {
		t.Fatalf("after user cancel: %+v", snap.PRs)
	}

	// A new head push runs watch again.
	h.advance(10 * time.Minute)
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	next := h.awaitStarted()
	if next.Head != "bbb222" || next.Trigger != policy.TriggerWatch {
		t.Fatalf("new head attempt = %+v, want watch on bbb222", next)
	}
	h.finishAndWait(next.ID, ExecResult{Draft: draftFor("o", "r", 1, "bbb222")})
}

func TestPreemptedAttemptDoesNotSaveDraftOrAutoPost(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	watchAttempt := h.awaitStarted()
	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "m2"}, "api"); err != nil {
		t.Fatal(err)
	}
	h.exec.waitCanceled(t, watchAttempt.ID)
	// Even if the preempted watch attempt races to return a successful draft on the same head,
	// it must be recorded as superseded with no draft saved and no auto-post.
	view := h.finishAndWait(watchAttempt.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	if view.Outcome != state.OutcomeSuperseded || view.DraftID != "" {
		t.Fatalf("preempted watch view = %+v, want superseded with no draft", view)
	}
	if drafts := h.bookKeysDrafts(t, key); len(drafts) != 0 {
		t.Fatalf("preempted watch saved %d drafts, want 0", len(drafts))
	}
	select {
	case id := <-h.publisher.posts:
		t.Fatalf("preempted watch triggered auto-post %q", id)
	case <-time.After(150 * time.Millisecond):
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("next trigger = %q, want manual", manual.Trigger)
	}
	h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
}

func TestRequestWhileManualRunningAndSameTickRetry(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r")}
	h.start()
	defer h.stop()
	h.releasePoll()

	key := state.NewPRKey("o", "r", 1)
	id1, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "m1"}, "api")
	if err != nil || id1 == "" {
		t.Fatalf("first request = (%q, %v)", id1, err)
	}
	m1 := h.awaitStarted()

	// Second request while m1 is still running must return "" (not m1.ID).
	id2, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "m2"}, "api")
	if err != nil {
		t.Fatal(err)
	}
	if id2 != "" {
		t.Fatalf("preempting request returned old/unexpected id %q, want empty", id2)
	}
	h.exec.waitCanceled(t, m1.ID)
	h.finishAndWait(m1.ID, ExecResult{Err: errors.New("canceled")})

	m2 := h.awaitStarted()
	if m2.Params.Model != "m2" {
		t.Fatalf("m2 params = %+v, want m2", m2.Params)
	}
	h.finishAndWait(m2.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})

	// Request again on the exact same fake-clock tick: must start a new attempt (not dropped).
	id3, err := h.engine.Request(h.ctx, key, state.ReviewParams{Model: "m3"}, "api")
	if err != nil || id3 == "" || id3 == m2.ID {
		t.Fatalf("same-tick request = (%q, %v), want fresh attempt ID", id3, err)
	}
	m3 := h.awaitStarted()
	if m3.ID != id3 || m3.Params.Model != "m3" {
		t.Fatalf("m3 = %+v, want id=%q model=m3", m3, id3)
	}
	h.finishAndWait(m3.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
}

func TestLiveStageProgressAndRecoveredHeadAndParams(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r")}
	h.start()
	h.releasePoll()

	key := state.NewPRKey("o", "r", 9)
	params := state.ReviewParams{Model: "m-custom", Full: true, Intensity: "thorough"}
	id, err := h.engine.Request(h.ctx, key, params, "cli")
	if err != nil || id == "" {
		t.Fatalf("request = (%q, %v)", id, err)
	}
	a := h.awaitStarted()
	h.exec.emitProgress(a.ID, Progress{Stage: "reviewing", Head: "deadbeef"})
	h.barrier()

	live, ok := h.engine.Attempt(a.ID)
	if !ok || live.Stage != "reviewing" || live.StageAt.IsZero() || live.Head != "deadbeef" {
		t.Fatalf("live attempt view = %+v", live)
	}
	if live.Params == nil || *live.Params != params {
		t.Fatalf("live params = %+v, want %+v", live.Params, params)
	}
	snap := h.engine.Snapshot()
	if len(snap.PRs) != 1 || snap.PRs[0].Running == nil || snap.PRs[0].Running.Stage != "reviewing" {
		t.Fatalf("snapshot running stage not updated: %+v", snap.PRs)
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 9, "deadbeef")})
	h.stop()

	// Restart a fresh engine over the same store and verify Head and Params recover.
	book2, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	w2 := newFakeWatcher()
	w2.results = []watch.Result{pullResult("o/r", "o", "r")}
	e2, err := New(Options{
		Store:         h.store,
		Book:          book2,
		Watcher:       w2,
		Executor:      newFakeExecutor(),
		Publisher:     newFakePublisher(),
		ShutdownGrace: 100 * time.Millisecond,
		LoadConfig:    func() (store.Config, error) { return h.cfg, nil },
		Clock:         h.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- e2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()
	// Wait for recovery snapshot to be published.
	deadline := time.Now().Add(3 * time.Second)
	for e2.Snapshot().Readiness != "ready" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	recovered, ok := e2.Attempt(a.ID)
	if !ok || recovered.Head != "deadbeef" || recovered.Params == nil || *recovered.Params != params {
		t.Fatalf("recovered attempt = %+v (ok=%v), want head=deadbeef params=%+v", recovered, ok, params)
	}
}

func TestShutdownWaitsForInFlightAutoPostAndRecordsPublished(t *testing.T) {
	h := newHarness(t)
	h.engine.shutdownGrace = 2 * time.Second
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	h.publisher.postGate = make(chan struct{})
	h.watcher.results = []watch.Result{
		pullResult("o/r", "o", "r", openPull(1, "me", "aaa111")),
	}
	h.start()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	a := h.awaitStarted()
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	select {
	case <-h.publisher.posts:
	case <-time.After(3 * time.Second):
		t.Fatal("auto-post did not start")
	}

	h.cancel()
	// Shutdown must wait for the in-flight AutoPost instead of abandoning it immediately.
	select {
	case <-h.done:
		t.Fatal("engine exited before in-flight AutoPost completed")
	case <-time.After(80 * time.Millisecond):
	}

	close(h.publisher.postGate)
	select {
	case <-h.done:
		h.stopped = true
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not exit after AutoPost finished")
	}
	view, ok := h.engine.Attempt(a.ID)
	if !ok || view.Publish == nil || view.Publish.Status != "posted" || view.Publish.ReviewID != 42 {
		t.Fatalf("published event lost during shutdown: %+v", view)
	}
}

func TestAPICallsAfterShutdownReturnWithoutDeadlock(t *testing.T) {
	h := newHarness(t)
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r")}
	h.start()
	h.releasePoll()
	h.stop()

	key := state.NewPRKey("o", "r", 1)
	if _, err := h.engine.Request(context.Background(), key, state.ReviewParams{}, "api"); !errors.Is(err, ErrStopped) {
		t.Fatalf("Request after stop = %v, want ErrStopped", err)
	}
	if err := h.engine.Cancel(context.Background(), key); !errors.Is(err, ErrStopped) {
		t.Fatalf("Cancel after stop = %v, want ErrStopped", err)
	}
	if err := h.engine.SetPaused(context.Background(), true); !errors.Is(err, ErrStopped) {
		t.Fatalf("SetPaused after stop = %v, want ErrStopped", err)
	}
	_ = h.engine.Attempts("", 10)
	_, _ = h.engine.Attempt("missing")
}

func TestRunnerPublisherAutoPostSkipsWhenDisabledOnDisk(t *testing.T) {
	pub := RunnerPublisher{
		LoadForPost: func() (store.Config, error) {
			return store.Config{Watch: store.WatchConfig{AutoPost: false}}, nil
		},
	}
	res := pub.AutoPost(context.Background(), "draft-1")
	if res.Status != "skipped" {
		t.Fatalf("AutoPost when disabled on disk = %+v, want skipped", res)
	}
}

func TestStartupReconcileRetriesTransientAndRecordsPublished(t *testing.T) {
	origBackoffs := reconcileBackoffs
	reconcileBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { reconcileBackoffs = origBackoffs })

	h := newHarness(t)
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaa111"}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	// Seed matching finished attempt for this draft.
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: "0000000000001bbbb", At: h.clock.Now().Add(-2 * time.Minute),
		PR: "o/r#1", Head: "aaa111", Trigger: "watch",
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvFinished, ID: "0000000000001bbbb", At: h.clock.Now().Add(-time.Minute),
		Head: "aaa111", Outcome: state.OutcomeSucceeded, DraftID: draft.ID,
	}); err != nil {
		t.Fatal(err)
	}
	claimed, token, err := h.book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := h.book.BeginPublish(claimed.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	_ = h.book.ReleaseDraft(claimed.ID, token)

	var calls atomic.Int32
	h.publisher.reconcileFn = func(ctx context.Context, draftID, intentID string) error {
		if calls.Add(1) == 1 {
			return &gh.APIError{Status: 503, Message: "service unavailable"}
		}
		_, tok, err := h.book.ClaimDraft(draftID)
		if err != nil {
			return err
		}
		defer h.book.ReleaseDraft(draftID, tok)
		return h.book.FinishPublish(draftID, tok, store.PostRecord{
			ReviewID: 99, HTMLURL: "https://github.com/o/r/pull/1#pullrequestreview-99",
			PostedAt: h.clock.Now(), PublishID: intent.ID,
		}, nil, false)
	}
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r")}
	h.start()
	defer h.stop()

	// Expect two reconcile calls (first transient failure, second succeeds).
	for i := range 2 {
		select {
		case <-h.publisher.reconciles:
		case <-time.After(3 * time.Second):
			t.Fatalf("missing reconcile call %d", i+1)
		}
	}
	h.releasePoll()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v, ok := h.engine.Attempt("0000000000001bbbb")
		if ok && v.Publish != nil && v.Publish.Status == "posted" && v.Publish.ReviewID == 99 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := h.engine.Attempt("0000000000001bbbb")
	t.Fatalf("reconciled publish not recorded on attempt: %+v", v)
}

func TestRecoveryFailedSkipsPollingAndDispatch(t *testing.T) {
	h := newHarness(t)
	// Seed an unfinished attempt in the prior month shard, and place a directory at
	// the current month shard path so AppendAttempt fails during startup recovery.
	prevMonth := h.clock.Now().AddDate(0, -1, 0)
	if err := h.store.AppendAttempt(state.AttemptEvent{
		Ev: state.EvStarted, ID: "0000000000001cccc", At: prevMonth,
		PR: "o/r#1", Head: "aaa111", Trigger: "watch",
	}); err != nil {
		t.Fatal(err)
	}
	curShard := filepath.Join(h.dir, "attempts", h.clock.Now().UTC().Format("2006-01")+".jsonl")
	if err := os.MkdirAll(curShard, 0o700); err != nil {
		t.Fatal(err)
	}
	h.start()
	defer h.stop()
	h.barrier()

	if got := h.engine.Snapshot().Readiness; got != "recovery_failed" {
		t.Fatalf("readiness = %q, want recovery_failed", got)
	}
	select {
	case <-h.watcher.pollStarted:
		t.Fatal("poll started despite recovery_failed")
	case <-time.After(150 * time.Millisecond):
	}
	key := state.NewPRKey("o", "r", 1)
	id, err := h.engine.Request(h.ctx, key, state.ReviewParams{}, "api")
	if err != nil {
		t.Fatal(err)
	}
	if id != "" {
		t.Fatalf("dispatched attempt %q despite recovery_failed", id)
	}
	h.expectNoStart()
}

var _ = review.NewWorkerPool
var _ = llm.Usage{}
