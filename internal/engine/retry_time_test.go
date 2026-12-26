package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWatchRetryShortensActualJobDeadline(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.JobTimeout = "8m"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	if first.JobTimeout != 8*time.Minute {
		t.Fatal(first.JobTimeout)
	}
	h.advance(6 * time.Minute)
	h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
	h.advance(time.Minute + time.Second)
	retry := h.awaitStarted()
	if retry.Retry != 1 || retry.JobTimeout != 6*time.Minute {
		t.Fatalf("retry: %+v", retry)
	}
	h.finishAndWait(retry.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
	var saved time.Duration
	_, err := h.store.ScanAttempts(func(ev state.AttemptEvent) error {
		if ev.ID == retry.ID && ev.Ev == state.EvStarted {
			saved = ev.JobTimeout
		}
		return nil
	})
	if err != nil || saved != retry.JobTimeout {
		t.Fatalf("persisted cap=%v err=%v", saved, err)
	}
}

func TestClearedManualInterruptionsKeepOwnEvidence(t *testing.T) {
	for _, owner := range []string{"me", "other"} {
		t.Run(owner, func(t *testing.T) {
			h := newHarness(t)
			now := h.clock.Now()
			key := state.NewPRKey("o", "r", 1)
			if err := h.book.SetRequest(key, state.Request{ID: "B", Head: "abc", RequestedAt: now.Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			for _, ev := range []state.AttemptEvent{
				{Ev: state.EvStarted, ID: "old", Login: owner, PR: key.String(), Head: "abc", Trigger: "manual", RequestID: "A", At: now.Add(-3 * time.Hour)},
				{Ev: state.EvFinished, ID: "old", Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderRejected), At: now.Add(-3*time.Hour + time.Minute)},
				{Ev: state.EvStarted, ID: "first", Login: "me", PR: key.String(), Head: "abc", Trigger: "manual", RequestID: "B", At: now.Add(-time.Hour), JobTimeout: 8 * time.Minute},
				{Ev: state.EvFinished, ID: "first", Outcome: state.OutcomeInterrupted, At: now.Add(-52 * time.Minute)},
				{Ev: state.EvStarted, ID: "last", Login: "me", PR: key.String(), Head: "abc", Trigger: "manual", RequestID: "B", At: now.Add(-30 * time.Minute), JobTimeout: 4 * time.Minute},
			} {
				if err := h.store.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			e, _ := recoverFinishForTest(t, h)
			e.watcher = h.watcher
			e.me = "me"
			e.settings.JobTimeout = 8 * time.Minute
			e.observeOpenPull(key, openPull(1, "me", "abc"), now)
			pr := e.prs[key]
			for i := range 2 {
				e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
				v := e.buildPRView(pr)
				s := v.Current
				if v.Request != nil || s.State != "failed" || s.Reason != "retry_time_exhausted" || s.Latest == nil || s.Latest.ID != "last" || s.LastFailure != nil || s.Attempts != 2 {
					t.Fatalf("decision %d: current=%+v evidence=%+v", i, s, pr.decision)
				}
			}
		})
	}
}

func TestRecoveredBudgetFailureCurrentRun(t *testing.T) {
	for _, tc := range []struct {
		trigger           policy.Trigger
		onlyInterruptions bool
	}{{policy.TriggerWatch, true}, {policy.TriggerWatch, false}, {policy.TriggerManual, true}, {policy.TriggerManual, false}} {
		h := newHarness(t)
		now := h.clock.Now()
		key := state.NewPRKey("o", "r", 1)
		outcome := state.OutcomeFailed
		if tc.onlyInterruptions {
			outcome = state.OutcomeInterrupted
		}
		var requestID string
		if tc.trigger == policy.TriggerManual {
			requestID = "manual-1"
			h.watcher.scopes[key.FullName()] = policy.RepoScope{WriteReview: true}
			if err := h.book.SetRequest(key, state.Request{ID: requestID, Head: "abc", RequestedAt: now.Add(-3 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: "one", Login: "me", PR: key.String(), Head: "abc", At: now.Add(-2 * time.Hour), Trigger: string(tc.trigger), RequestID: requestID, JobTimeout: 8 * time.Minute},
			{Ev: state.EvFinished, ID: "one", At: now.Add(-114 * time.Minute), Outcome: outcome, ErrorClass: string(policy.ErrClassProviderTransient)},
			{Ev: state.EvStarted, ID: "two", Login: "me", PR: key.String(), Head: "abc", At: now.Add(-time.Hour), Trigger: string(tc.trigger), RequestID: requestID, Retry: 1, JobTimeout: 6 * time.Minute},
		} {
			if err := h.store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
		e, _ := recoverFinishForTest(t, h)
		e.watcher = h.watcher
		e.me = "me"
		e.observeOpenPull(key, openPull(1, "me", "abc"), now)
		pr := e.prs[key]
		e.settings.JobTimeout = 8 * time.Minute
		in := e.input(pr, now)
		e.applyDecision(pr, policy.Decide(in), now)
		got := e.buildPRView(pr).Current
		if got.State != "failed" || got.Latest == nil || got.Latest.ID != "two" || got.Latest.Outcome != state.OutcomeInterrupted {
			t.Fatalf("current=%+v decision=%+v", got, pr.decision)
		}
		if tc.onlyInterruptions {
			if got.LastFailure != nil || got.Reason != "retry_time_exhausted" {
				t.Fatal(got)
			}
		} else if got.LastFailure == nil || got.LastFailure.ID != "one" {
			t.Fatal(got)
		}
		e.me = "other"
		if other := e.buildPRView(pr).Current; other.State != "unknown" || other.LastFailure != nil {
			t.Fatalf("account boundary crossed: %+v", other)
		}
		e.me = "me"
		in.Settings.JobTimeout = 10 * time.Minute
		if d := policy.Decide(in); d.RetryTimeLimit != 3*time.Minute {
			t.Fatalf("recovered cap: %+v summaries=%+v", d, pr.summaries)
		}
		if tc.trigger == policy.TriggerManual {
			e.applyDecision(pr, policy.Decide(e.input(pr, now)), now)
			v := e.buildPRView(pr)
			if v.Request != nil || v.Reason != policy.ReasonNotWatched || v.Current.State != "failed" || v.Current.Reason != "retry_time_exhausted" || (v.Current.LastFailure == nil) != tc.onlyInterruptions {
				t.Fatalf("lost manual outcome after clearing request: %+v", v.Current)
			}
			e.settings.JobTimeout = 10 * time.Minute
			if s := e.buildPRView(pr).Current; s.State == "failed" {
				t.Fatalf("charged downtime to interrupted manual attempt: %+v", s)
			}
		}
	}
}
