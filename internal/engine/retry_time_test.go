package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestManualFailureBackoffAfterClosingAndReopening(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	now := h.clock.Now()
	if err := h.book.SetRequest(key, state.Request{ID: "manual", Head: "same", RequestedAt: now.Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: "long", RequestID: "manual", Login: "me", PR: key.String(), Head: "same", Trigger: "manual", At: now.Add(-time.Hour)},
		{Ev: state.EvFinished, ID: "long", Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderTransient), At: now},
	} {
		if err := h.store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := recoverFinishForTest(t, h)
	e.watcher = h.watcher
	e.me = "me"
	e.settings.JobTimeout = 90 * time.Minute
	e.settings.Debounce = 10 * time.Second
	e.observeOpenPull(key, openPull(1, "me", "same"), now)
	pr := e.prs[key]
	if d := policy.Decide(e.input(pr, now)); d.Reason != policy.ReasonRetryBackoff || d.Trigger != policy.TriggerManual {
		t.Fatal(d)
	}
	if err := e.closePull(key); err != nil {
		t.Fatal(err)
	}
	e.bgWG.Wait()
	if e.book.Request(key) != nil {
		t.Fatal("closed PR kept request")
	}
	e.observeOpenPull(key, openPull(1, "me", "same"), now)
	d := policy.Decide(e.input(pr, now.Add(11*time.Second)))
	if d.Action != policy.ActionWait || d.Reason != policy.ReasonRetryBackoff || !d.At.Equal(now.Add(10*time.Minute)) || d.Retry != 0 {
		t.Fatalf("unprotected first watch: %+v", d)
	}
	pr.decision = d
	if got := e.buildPRView(pr).Current; got.State != "retry" || !got.NextAt.Equal(d.At) || got.LastFailure == nil || got.LastFailure.ID != "long" {
		t.Fatalf("hidden first watch backoff: %+v", got)
	}
	e.me = "other"
	if got := e.buildPRView(pr).Current; got.LastFailure != nil || !got.NextAt.IsZero() || got.State != "unknown" {
		t.Fatalf("another account saw backoff evidence: %+v", got)
	}
	e.me = "me"
	if d := policy.Decide(e.input(pr, now.Add(10*time.Minute))); d.Action != policy.ActionRun || d.Trigger != policy.TriggerWatch || d.Retry != 0 || d.RetryTimeLimit != 75*time.Minute {
		t.Fatalf("wrong first watch allowance: %+v", d)
	}
}

func TestFirstWatchBackoffSelectsEarlierManualFailure(t *testing.T) {
	h := newHarness(t)
	key := state.NewPRKey("o", "r", 1)
	now := h.clock.Now()
	for _, run := range []struct {
		id            string
		start, finish time.Duration
	}{{"long", -61 * time.Minute, -time.Minute}, {"short", -30 * time.Second, 0}} {
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: run.id, RequestID: "request-" + run.id, Login: "me", PR: key.String(), Head: "same", Trigger: "manual", At: now.Add(run.start)},
			{Ev: state.EvFinished, ID: run.id, Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderTransient), At: now.Add(run.finish)},
		} {
			if err := h.store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	e, _ := recoverFinishForTest(t, h)
	e.watcher, e.me = h.watcher, "me"
	e.settings.JobTimeout, e.settings.Debounce = 90*time.Minute, time.Second
	e.observeOpenPull(key, openPull(1, "me", "same"), now)
	pr := e.prs[key]
	d := policy.Decide(e.input(pr, now.Add(2*time.Second)))
	if d.Reason != policy.ReasonRetryBackoff || d.FailedAttemptID != "long" || !d.At.Equal(now.Add(9*time.Minute)) || d.Retry != 0 {
		t.Fatalf("wrong controlling failure: %+v", d)
	}
	pr.decision = d
	if got := e.buildPRView(pr).Current; got.State != "retry" || !got.NextAt.Equal(d.At) || got.LastFailure == nil || got.LastFailure.ID != "long" || got.Attempts != 1 {
		t.Fatalf("lost first-watch delay: %+v", got)
	}
	e.me = "other"
	if got := e.buildPRView(pr).Current; got.LastFailure != nil || !got.NextAt.IsZero() || got.State != "unknown" {
		t.Fatalf("foreign backoff: %+v", got)
	}
}

func TestLegacyFirstWatchBackoffShowsOnlySchedule(t *testing.T) {
	for _, trigger := range []policy.Trigger{policy.TriggerManual, policy.TriggerBatchRetry} {
		t.Run(string(trigger), func(t *testing.T) {
			h := newHarness(t)
			key := state.NewPRKey("o", "r", 1)
			now := h.clock.Now()
			for _, ev := range []state.AttemptEvent{
				{Ev: state.EvStarted, ID: "legacy", Trigger: string(trigger), PR: key.String(), Head: "same", At: now.Add(-time.Hour)},
				{Ev: state.EvFinished, ID: "legacy", Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassProviderTransient), Error: "private failure", At: now},
			} {
				if err := h.store.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			if trigger == policy.TriggerBatchRetry {
				// A batch alone is terminal. A later superseded request makes
				// the head eligible again while the earlier delay still applies.
				for _, ev := range []state.AttemptEvent{
					{Ev: state.EvStarted, ID: "later", Trigger: "manual", PR: key.String(), Head: "same", At: now},
					{Ev: state.EvFinished, ID: "later", Outcome: state.OutcomeSuperseded, At: now},
				} {
					if err := h.store.AppendAttempt(ev); err != nil {
						t.Fatal(err)
					}
				}
			}
			e, _ := recoverFinishForTest(t, h)
			e.watcher, e.initialLogin = h.watcher, "me"
			e.settings.JobTimeout, e.settings.Debounce = 90*time.Minute, time.Second
			e.observeOpenPull(key, openPull(1, "me", "same"), now)
			pr := e.prs[key]
			pr.decision = policy.Decide(e.input(pr, now.Add(2*time.Second)))
			want := now.Add(10 * time.Minute)
			if d := pr.decision; d.Reason != policy.ReasonRetryBackoff || d.FailedAttemptID != "legacy" || !d.At.Equal(want) || d.Retry != 0 {
				t.Fatalf("expected first-watch delay: %+v", d)
			}
			hidden := func() {
				t.Helper()
				if s := e.buildPRView(pr).Current; s.State != "unknown" || s.Reason != "" || !s.NextAt.IsZero() || s.LastFailure != nil || s.Latest != nil {
					t.Fatalf("unverified or unrelated retry: %+v", s)
				}
			}
			hidden()
			e.me = "me"
			v := e.buildPRView(pr)
			s := v.Current
			if s.State != "retry" || s.Reason != string(policy.ReasonRetryBackoff) || !s.NextAt.Equal(want) ||
				s.Attempts != 0 || s.Latest != nil || s.LastFailure != nil || v.Last != nil || s.RetryEligible != nil {
				t.Fatalf("expected only the schedule, got %+v", s)
			}
			if e.matchesFailure(key, ReviewTarget{Head: "same", Account: "me", AttemptID: "legacy"}) || e.currentOwner(pr, e.attempts["legacy"]) {
				t.Fatal("schedule granted ownership or retry authority")
			}
			pr.obs.HeadSHA = "new"
			hidden()
			pr.obs.HeadSHA = "same"
			e.clearReviewerFacts()
			e.me = "other"
			hidden()
		})
	}
}

func TestShortenedAttemptSettlesAtActualTimeLimit(t *testing.T) {
	for _, elapsed := range []time.Duration{8 * time.Second, 10 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Watch.AutoPost = true
			h.cfg.Watch.Debounce = "1ms"
			h.cfg.Watch.JobTimeout = "8m"
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "same"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(2 * time.Millisecond)
			for i, spent := range []time.Duration{6 * time.Minute, 5*time.Minute + 50*time.Second} {
				a := h.awaitStarted()
				h.advance(spent)
				h.finishAndWait(a.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
				h.advance(policy.Backoff(i+1) + time.Second)
			}
			a := h.awaitStarted()
			if a.Retry != 2 || a.JobTimeout != 10*time.Second {
				t.Fatalf("last allowance: %+v", a)
			}
			d := draftFor("o", "r", 1, "same")
			d.Findings = []finding.Finding{{ID: "kept", Title: "verified"}}
			d.IncompleteDirections = []string{"2. blocked"}
			d.Coverage = &store.CoverageSummary{Status: store.CoveragePartial, CompletedDirections: 1, FailedDirections: 1}
			h.advance(elapsed)
			v := h.finishAndWait(a.ID, ExecResult{Draft: d, retryIfTime: &review.IncompleteRetryableError{FailedAgents: []string{"reviewer-d2"}, Cause: review.ErrReviewTimeout}})
			if elapsed < a.JobTimeout {
				if v.Outcome != state.OutcomeFailed || v.ErrorClass != policy.ErrClassIncompleteRetry || v.DraftID != "" {
					t.Fatalf("premature fallback: %+v", v)
				}
				h.advance(policy.Backoff(3) + time.Second)
				next := h.awaitStarted()
				if next.Retry != 3 || next.JobTimeout != 2*time.Second {
					t.Fatalf("lost remaining retry: %+v", next)
				}
				h.finishAndWait(next.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 401}})
				return
			}
			if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" || v.Publish == nil || v.Publish.Status != "skipped" || v.Publish.Reason != ReasonDraftIncomplete {
				t.Fatalf("terminal partial not saved locally: %+v", v)
			}
			saved, err := h.book.LoadDraft(v.DraftID)
			if err != nil || !saved.IsIncomplete() || saved.Status != store.DraftOpen || saved.PublishIntent != nil || len(saved.Findings) != 1 || saved.Findings[0].Title != "verified" {
				t.Fatalf("partial draft lost: %+v %v", saved, err)
			}
			h.advance(5 * time.Minute)
			h.expectNoStart()
			select {
			case id := <-h.publisher.posts:
				t.Fatalf("partial draft posted: %s", id)
			default:
			}
		})
	}
}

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
