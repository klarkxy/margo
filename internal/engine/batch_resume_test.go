package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestProviderCooldownKeepsHealthyPoolMembersAvailable(t *testing.T) {
	now := time.Now()
	cfg := store.DefaultConfig()
	cfg.Pools = map[string]store.PoolConfig{"pool": {Models: []string{"up/one", "up/two"}}}
	current := &runningAttempt{selection: "@pool", endpointConfig: cfg}
	first := breakerKeyFor(cfg, "up/one")
	second := breakerKeyFor(cfg, "up/two")
	failures := map[string]error{first: &llm.HTTPError{StatusCode: 429, RetryAfter: 6 * time.Minute}}
	if due := current.providerRetryTime(policy.ErrClassProviderTransient, first, failures, nil, nil, now); !due.IsZero() {
		t.Fatalf("healthy candidate delayed until %v", due)
	}
	failures[second] = &llm.HTTPError{StatusCode: 503, RetryAfter: 3 * time.Minute}
	if due := current.providerRetryTime(policy.ErrClassProviderTransient, first, failures, nil, nil, now); !due.Equal(now.Add(3 * time.Minute)) {
		t.Fatalf("expected earliest reset, got %v", due)
	}
	// Sequential failover: earlier candidate error arrives via failoverLimits, terminal candidate via failures.
	failover := map[string]error{first: &llm.HTTPError{StatusCode: 503, RetryAfter: 5 * time.Minute}}
	finalOnly := map[string]error{second: &llm.HTTPError{StatusCode: 503, RetryAfter: 3 * time.Minute}}
	if due := current.providerRetryTime(policy.ErrClassProviderTransient, second, finalOnly, failover, nil, now); !due.Equal(now.Add(3 * time.Minute)) {
		t.Fatalf("sequential failover lost Retry-After: got %v", due)
	}
	// Breaker-skipped candidate: first candidate already cooled down in breaker, second returned 503 Retry-After.
	breakers := policy.NewBreakerSet()
	breakers.RecordLimitForPR(first, &llm.HTTPError{StatusCode: 429, RetryAfter: 4 * time.Minute}, now, "")
	finalLater := map[string]error{second: &llm.HTTPError{StatusCode: 503, RetryAfter: 6 * time.Minute}}
	if due := current.providerRetryTime(policy.ErrClassProviderTransient, second, finalLater, nil, breakers, now); !due.Equal(now.Add(4 * time.Minute)) {
		t.Fatalf("breaker-skipped candidate ignored: got %v", due)
	}
	// Joined 400 + 503 Retry-After on earlier failover candidate must not mask its cooldown.
	mixedFailover := map[string]error{first: errors.Join(&llm.HTTPError{StatusCode: 400}, &llm.HTTPError{StatusCode: 503, RetryAfter: 8 * time.Minute})}
	if due := current.providerRetryTime(policy.ErrClassProviderTransient, second, finalLater, mixedFailover, nil, now); !due.Equal(now.Add(6 * time.Minute)) {
		t.Fatalf("sibling 400 masked failover 503 Retry-After: got %v", due)
	}
}

func TestBatchRetryChecksAccountAgainAfterBackoff(t *testing.T) {
	queue := newPrepareQueue(t, nil, false)
	queue.online.Store(true)
	commit := seedBatch(t, queue.harness, 1)
	if _, err := queue.engine.CommitBatchRetry(queue.ctx, commit); err != nil {
		t.Fatal(err)
	}
	first := queue.awaitStarted()
	if first.retryBinding == nil {
		t.Fatal("batch lost account binding")
	}
	if _, err := first.retryBinding.Bind(queue.ctx, queue.checks.GitHub(), first.Me); err != nil {
		t.Fatal(err)
	}
	queue.finishAndWait(first.ID, ExecResult{Err: &llm.StreamClosedError{Truncated: true}})
	if err := queue.engine.call(queue.ctx, func() error {
		queue.engine.watcher = &liveClientWatcher{queue.watcher, &gh.Client{User: "other"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queue.advance(policy.Backoff(1))
	queue.expectNoStart()
	view := queue.engine.Snapshot().PRs[0]
	if view.Request == nil || view.Request.ID != first.RequestID || view.Reason != policy.ReasonIdentityUnknown {
		t.Fatalf("did not hold a stale account: %+v", view)
	}
	if err := queue.engine.call(queue.ctx, func() error {
		queue.engine.me = "other"
		queue.engine.decideAndDispatch(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if queue.book.Request(first.PR) != nil {
		t.Fatal("account change left a retry behind")
	}
	queue.expectNoStart()
}

func TestBatchProviderRetryKeepsReceipt(t *testing.T) {
	for _, mode := range []string{"resume", "stop-waiting", "stop-running", "replace"} {
		t.Run(mode, func(t *testing.T) {
			queue := newPrepareQueue(t, nil, false)
			queue.online.Store(true)
			commit := seedBatch(t, queue.harness, 1)
			service := queue.engine
			if _, err := service.CommitBatchRetry(queue.ctx, commit); err != nil {
				t.Fatal(err)
			}
			first := queue.awaitStarted()
			stop := func() {
				t.Helper()
				if _, err := service.StopBatchRetry(queue.ctx, commit.BatchID); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "stop-running" {
				stop()
			}
			queue.finishAndWait(first.ID, ExecResult{Err: &llm.StreamClosedError{Truncated: true}})
			queue.barrier()
			if mode == "stop-running" {
				if queue.book.Request(first.PR) != nil {
					t.Fatal("stopped batch would retry")
				}
				queue.advance(2 * time.Minute)
				queue.expectNoStart()
				return
			}
			status, err := service.BatchRetryProgress(queue.ctx, commit.BatchID)
			if err != nil || status.Done || len(status.Items) != 1 || status.Items[0].Status != "deferred" || status.Items[0].Reason != "retry_backoff" {
				t.Fatalf("unexpected progress %+v %v", status, err)
			}
			if row := status.Items[0]; row.Retry != 1 || row.RetryLimit != policy.MaxRetries || !row.NextAt.Equal(queue.clock.Now().Add(policy.Backoff(1))) {
				t.Fatalf("missing retry details: %+v", row)
			}
			running := service.Snapshot().PRs[0].Current
			if running.State != "retry" || running.Retry != 1 || running.RetryLimit != policy.MaxRetries || running.LastFailure == nil || running.LastFailure.ID != first.ID || running.NextAt.IsZero() {
				t.Fatalf("missing retry info: %+v", running)
			}
			if mode == "stop-waiting" {
				stop()
				queue.advance(2 * time.Minute)
				queue.expectNoStart()
				if queue.book.Request(first.PR) != nil {
					t.Fatal("user stop kept the batch request")
				}
				return
			}
			if mode == "replace" {
				if _, err := service.Request(queue.ctx, first.PR, state.ReviewParams{Model: "replacement"}, "tray"); err != nil {
					t.Fatal(err)
				}
				manual := queue.awaitStarted()
				if manual.Trigger != policy.TriggerManual || manual.RequestID == first.RequestID {
					t.Fatal(manual)
				}
				queue.finishAndWait(manual.ID, ExecResult{})
				queue.advance(2 * time.Minute)
				queue.expectNoStart()
				return
			}
			queue.advance(policy.Backoff(1) - time.Millisecond)
			queue.expectNoStart()
			queue.advance(time.Millisecond)
			second := queue.awaitStarted()
			if second.RequestID != first.RequestID || second.Retry != 1 || second.Params.Fresh || second.ExpectedHead != first.ExpectedHead || second.Trigger != policy.TriggerBatchRetry {
				t.Fatal(second)
			}
			queue.finishAndWait(second.ID, ExecResult{Draft: draftFor("o", "bad", first.PR.Number, first.Head)})
			status, err = service.BatchRetryProgress(queue.ctx, commit.BatchID)
			if err != nil || !status.Done || status.Items[0].Status != "finished" || status.Items[0].Reason != state.OutcomeSucceeded {
				t.Fatalf("missing final receipt: %+v %v", status, err)
			}
		})
	}
}

func TestBatchRetrySurvivesRestartDuringStreamCooldown(t *testing.T) {
	for _, mode := range []string{"resume", "pause", "stop", "different head"} {
		t.Run(mode, func(t *testing.T) {
			queue := newPrepareQueue(t, nil, false)
			queue.online.Store(true)
			commit := seedBatch(t, queue.harness, 1)
			if _, err := queue.engine.CommitBatchRetry(queue.ctx, commit); err != nil {
				t.Fatal(err)
			}
			first := queue.awaitStarted()
			queue.finishAndWait(first.ID, ExecResult{Err: &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}})
			queue.barrier()
			nextAt := queue.clock.Now().Add(5 * time.Minute)
			if current := queue.engine.Snapshot().PRs[0].Current; current.State != "retry" || !current.NextAt.Equal(nextAt) {
				t.Fatalf("cooldown not shown: %+v", current)
			}
			if mode == "pause" {
				if err := queue.engine.SetPaused(queue.ctx, true); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "stop" {
				if _, err := queue.engine.StopBatchRetry(queue.ctx, commit.BatchID); err != nil {
					t.Fatal(err)
				}
			}
			queue.stop()
			reopened := reopenHandoff(t, queue.harness)
			reopened.engine.executor = queueExecutor{reopened.exec, queue.checks.GitHub()}
			reopened.engine.watcher = localReads{reopened.watcher, queue.checks.GitHub()}
			head := "abc"
			if mode == "different head" {
				head = "def"
			}
			reopened.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", head))}
			reopened.start()
			defer reopened.stop()
			if mode == "pause" {
				reopened.barrier()
				reopened.advance(time.Minute)
				reopened.expectNoStart()
				if request := reopened.book.Request(first.PR); request == nil || request.ID != first.RequestID {
					t.Fatal("paused restart lost the queued request")
				}
				if err := reopened.engine.SetPaused(reopened.ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			reopened.releasePoll()
			status, err := reopened.engine.BatchRetryProgress(reopened.ctx, commit.BatchID)
			if err != nil || len(status.Items) != 1 || status.Items[0].RequestID != first.RequestID {
				t.Fatalf("lost receipt %+v %v", status, err)
			}
			if mode == "stop" || mode == "different head" {
				if !status.Done || reopened.book.Request(first.PR) != nil {
					t.Fatalf("resurrected request: %+v", status)
				}
				return
			}
			if status.Done || status.Items[0].Status != "deferred" {
				t.Fatalf("earlier failure prematurely finished batch: %+v", status)
			}
			index, err := reopened.engine.ActiveBatchRetries(reopened.ctx)
			if err != nil || len(index.IDs) != 1 || index.IDs[0] != commit.BatchID {
				t.Fatalf("undiscoverable receipt: %+v %v", index, err)
			}
			reopened.advance(nextAt.Sub(reopened.clock.Now()) - time.Millisecond)
			reopened.expectNoStart()
			reopened.advance(time.Millisecond)
			retry := reopened.awaitStarted()
			if retry.Retry != 1 || retry.Trigger != policy.TriggerBatchRetry || retry.RequestID != first.RequestID || retry.ExpectedHead != first.Head || retry.Params.Fresh {
				t.Fatalf("changed scope on resume: %+v", retry)
			}
			reopened.finishAndWait(retry.ID, ExecResult{Draft: draftFor("o", "bad", first.PR.Number, first.Head)})
			status, err = reopened.engine.BatchRetryProgress(reopened.ctx, commit.BatchID)
			if err != nil || !status.Done || status.Items[0].Reason != state.OutcomeSucceeded || reopened.book.Request(first.PR) != nil {
				t.Fatalf("didn't settle: %+v %v", status, err)
			}
			reopened.advance(time.Minute)
			reopened.expectNoStart()
		})
	}
}

func TestStoppedRunningBatchPreservesClosedStateAndPartialDraft(t *testing.T) {
	t.Run("closed PR", func(t *testing.T) {
		queue := newPrepareQueue(t, nil, false)
		queue.online.Store(true)
		commit := seedBatch(t, queue.harness, 1)
		if _, err := queue.engine.CommitBatchRetry(queue.ctx, commit); err != nil {
			t.Fatal(err)
		}
		first := queue.awaitStarted()
		if _, err := queue.engine.StopBatchRetry(queue.ctx, commit.BatchID); err != nil {
			t.Fatal(err)
		}
		queue.finishAndWait(first.ID, ExecResult{
			Err:      runner.ErrRefused,
			ClosedPR: &gh.PR{BaseRepo: first.PR.FullName(), Number: first.PR.Number, State: "closed"},
		})
		queue.barrier()
		if got := queue.engine.Snapshot().PRs[0].State; got != "closed" {
			t.Fatalf("stopped batch dropped verified closed PR state: %q", got)
		}
	})

	t.Run("partial draft on stop", func(t *testing.T) {
		queue := newPrepareQueue(t, nil, false)
		queue.online.Store(true)
		commit := seedBatch(t, queue.harness, 1)
		if _, err := queue.engine.CommitBatchRetry(queue.ctx, commit); err != nil {
			t.Fatal(err)
		}
		first := queue.awaitStarted()
		if _, err := queue.engine.StopBatchRetry(queue.ctx, commit.BatchID); err != nil {
			t.Fatal(err)
		}
		partial := draftFor("o", "bad", first.PR.Number, first.Head)
		view := queue.finishAndWait(first.ID, ExecResult{
			Draft:       partial,
			retryIfTime: &review.IncompleteRetryableError{FailedAgents: []string{"d2"}, Cause: errors.New("turn limit")},
		})
		if view.Outcome != state.OutcomeSucceeded || view.DraftID == "" || view.Publish == nil || view.Publish.Reason != ReasonDraftIncomplete {
			t.Fatalf("stopped batch discarded completed partial draft: %+v", view)
		}
		if len(view.Publish.Warnings) == 0 || view.Publish.Warnings[0] == "The job deadline expired. Completed directions are saved locally for manual review." {
			t.Fatalf("stopped batch misreported partial draft warning as deadline expiry: %+v", view.Publish.Warnings)
		}
	})
}

func TestBlockedRepoDoesNotMaskFinishedBatchItem(t *testing.T) {
	queue := newPrepareQueue(t, nil, false)
	queue.online.Store(true)
	commit := seedBatch(t, queue.harness, 1)
	if _, err := queue.engine.CommitBatchRetry(queue.ctx, commit); err != nil {
		t.Fatal(err)
	}
	first := queue.awaitStarted()
	if err := queue.engine.call(queue.ctx, func() error {
		queue.watcher.scopes["o/bad"] = policy.RepoScope{Watched: true, Blocked: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queue.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 400}})
	queue.barrier()
	status, err := queue.engine.BatchRetryProgress(queue.ctx, commit.BatchID)
	if err != nil || !status.Done || status.Items[0].Status != "finished" || status.Items[0].Reason != state.OutcomeFailed {
		t.Fatalf("blocked repo masked terminal batch failure: %+v err=%v", status, err)
	}
}

func TestCLIRetryCancelBeforeFirstDiscovery(t *testing.T) {
	h := newHarness(t)
	h.engine.initialLogin = "me"
	h.watcher.scopes["o/r"] = policy.RepoScope{Blocked: true}
	key := state.NewPRKey("o", "r", 7)
	req := state.Request{
		ID:             newRequestID(h.clock.Now()),
		Account:        "me",
		RetryAttemptID: "prev-attempt",
		Head:           "abc",
		Via:            ViaCLIRetry,
		RequestedAt:    h.clock.Now(),
	}
	if err := h.book.SetRequest(key, req); err != nil {
		t.Fatal(err)
	}
	h.engine.pr(key)
	h.start()
	defer h.stop()
	h.barrier()
	progress, err := h.engine.ReviewRequest(h.ctx, req.ID)
	if err != nil || progress.State != "queued" || progress.Target == nil {
		t.Fatalf("queued cli_retry lost cancel target before discovery: %+v err=%v", progress, err)
	}
	if err := h.engine.CancelTarget(h.ctx, key, *progress.Target); err != nil {
		t.Fatalf("cancel queued cli_retry before discovery failed: %v", err)
	}
}
