package engine

import (
	"errors"
	"os"
	"path/filepath"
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
	if h.watcher.polls >= 2 {
		h.releasePoll()
		h.advance(2 * time.Millisecond)
	}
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
	if h.watcher.checksCalls != 1 {
		t.Fatalf("checks calls = %d, want 1", h.watcher.checksCalls)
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

var _ = review.NewWorkerPool
var _ = llm.Usage{}
