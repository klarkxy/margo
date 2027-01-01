package policy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestSoftDegradeWrappedModelFailures(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	network := &url.Error{Op: "Post", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}}
	closed := &llm.StreamClosedError{Truncated: true, Err: io.ErrUnexpectedEOF}
	for _, err := range []error{network, io.ErrUnexpectedEOF, &llm.TransportError{Err: context.Canceled}, &gh.APIError{Status: 503}} {
		if IsSoftDegradeEligible(err) {
			t.Errorf("unexpected endpoint signal from %T", err)
		}
	}
	for _, err := range []error{&llm.TransportError{Err: network}, closed, &llm.StreamBreakerError{Drops: 2, Cause: closed}} {
		s := NewBreakerSet()
		s.RecordSoftSignal("p/a", "attempt:d1", "1", err, now)
		at := now.Add(time.Second)
		if !s.RecordSoftSignal("p/a", "attempt:d2", "2", err, at) || !s.DegradedUntil("p/a", at).Equal(at.Add(SoftDegradeDuration)) {
			t.Errorf("two independent %T failures did not degrade the endpoint", err)
		}
	}
}

func TestSoftDegradeBurstRetainsDistinctSources(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := NewBreakerSet()
	err := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}
	s.RecordSoftSignal("p/a", "quiet", "first", err, now)
	for i := range maxSoftSignalEvents + 2 {
		s.RecordSoftSignal("p/a", "busy", fmt.Sprint(i), err, now.Add(time.Second))
	}
	at := now.Add(20 * time.Second)
	s.RecordSoftSignal("p/a", "busy", "latest", err, at)
	if got := s.DegradedUntil("p/a", at); !got.Equal(at.Add(SoftDegradeDuration)) {
		t.Fatalf("quiet role evicted during burst, degraded until %v", got)
	}
	if n := len(s.breakers["p/a"].softSignals); n > maxSoftSignalEvents {
		t.Fatalf("retained %d events", n)
	}
	gen := s.SoftGeneration("p/a")
	s.RecordSoftSignal("p/a", "busy", "after-window", err, now.Add(SoftDegradeWindow+time.Second))
	if s.SoftGeneration("p/a") != gen {
		t.Fatal("expired quiet role prolonged degradation")
	}
}

func TestSoftDegradeSignalsGenerationAndExpiry(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := NewBreakerSet()
	keyA := "p1/model-a"

	// F02: Excluded errors must never trigger soft degradation.
	excluded := []error{
		context.Canceled,
		&llm.RequestError{Err: context.DeadlineExceeded},
		&llm.HTTPError{StatusCode: http.StatusBadRequest, Body: "content rejected"},
		&llm.HTTPError{StatusCode: http.StatusUnprocessableEntity, Body: "invalid"},
		&gh.APIError{Status: 503, Message: "github transient"},
	}
	for i, err := range excluded {
		if s.RecordSoftSignal(keyA, "role-"+string(rune('a'+i)), "ev-"+string(rune('a'+i)), err, now) {
			t.Fatalf("excluded error %T triggered soft degradation", err)
		}
	}
	if s.IsDegraded(keyA, now) {
		t.Fatal("excluded errors must not degrade endpoint")
	}

	// Single role failing twice must NOT trigger soft degradation (needs >= 2 distinct roles/attempts).
	err503 := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "overloaded"}
	if s.RecordSoftSignal(keyA, "att1:survey", "ev-1", err503, now) {
		t.Fatal("1st signal should not degrade")
	}
	if s.RecordSoftSignal(keyA, "att1:survey", "ev-2", err503, now.Add(time.Second)) {
		t.Fatal("same role failing twice should not degrade")
	}
	// Duplicate eventID from another role is deduplicated.
	if s.RecordSoftSignal(keyA, "att2:reviewer", "ev-1", err503, now.Add(2*time.Second)) {
		t.Fatal("duplicate eventID must not trigger degradation")
	}
	if s.IsDegraded(keyA, now.Add(2*time.Second)) {
		t.Fatal("should not be degraded yet")
	}

	// Capture old softGen BEFORE degradation enters (for stale-success test F03).
	staleSoftGen := s.SoftGeneration(keyA)

	// 2nd distinct role within 30s window triggers 30s soft degradation!
	t1 := now.Add(5 * time.Second)
	if !s.RecordSoftSignal(keyA, "att2:reviewer", "ev-3", &llm.StreamIdleError{Idle: 2 * time.Minute}, t1) {
		t.Fatal("2nd distinct role failure within 30s should enter soft degradation")
	}
	if !s.IsDegraded(keyA, t1) {
		t.Fatal("expected IsDegraded=true")
	}
	if st := s.EndpointStatuses([]string{keyA}, t1); len(st) != 1 || st[0].State != "degraded" || !st[0].Until.Equal(t1.Add(SoftDegradeDuration)) {
		t.Fatalf("EndpointStatuses degraded = %+v", st)
	}
	// Hard breaker must STILL be closed (soft signal never touches hard breaker failures).
	if !s.IsHealthy(keyA, t1) {
		t.Fatal("soft signal must not trip hard breaker")
	}

	// F03: Stale success from older softGen CANNOT clear newer soft degradation!
	if s.ClearSoftDegradeForGeneration(keyA, staleSoftGen, t1.Add(time.Second)) {
		t.Fatal("stale softGen must not clear newer soft degradation")
	}
	if !s.IsDegraded(keyA, t1.Add(time.Second)) {
		t.Fatal("endpoint should remain degraded after stale success")
	}

	// Validated success matching current softGen clears soft degradation immediately!
	currentSoftGen := s.SoftGeneration(keyA)
	if !s.ClearSoftDegradeForGeneration(keyA, currentSoftGen, t1.Add(2*time.Second)) {
		t.Fatal("matching softGen should clear soft degradation")
	}
	if s.IsDegraded(keyA, t1.Add(2*time.Second)) {
		t.Fatal("endpoint should be healthy after validated recovery")
	}

	// Window expiry clears soft degradation automatically after 30s.
	t2 := t1.Add(time.Minute)
	s.RecordSoftSignal(keyA, "r1", "e1", err503, t2)
	s.RecordSoftSignal(keyA, "r2", "e2", &llm.TransportError{Err: context.DeadlineExceeded}, t2.Add(time.Second))
	if !s.IsDegraded(keyA, t2.Add(2*time.Second)) {
		t.Fatal("expected degraded after 2nd round")
	}
	if s.IsDegraded(keyA, t2.Add(time.Second+SoftDegradeDuration)) {
		t.Fatal("soft degradation should expire after 30s")
	}
}

func TestBreaker100CyclesRecoveryAndRestoreCooldown(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewBreakerSet()
	key := "p1/model-a"
	err503 := &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "overloaded"}

	for cycle := range 100 {
		// Trip breaker with 3 transient failures.
		for range 3 {
			s.RecordError(key, err503, ErrClassProviderTransient, now)
			now = now.Add(time.Second)
		}
		openUntil := s.OpenUntil(key, now)
		if openUntil.IsZero() {
			t.Fatalf("cycle %d: expected breaker open", cycle)
		}
		// Advance past cooldown -> half-open, single probe only!
		now = openUntil.Add(time.Second)
		adm1 := s.AdmitEndpoint(key, "probe-1", now)
		if !adm1.Allowed || !adm1.Lease.Valid() {
			t.Fatalf("cycle %d: expected first half-open probe admitted, got %+v", cycle, adm1)
		}
		if adm2 := s.AdmitEndpoint(key, "probe-2", now); adm2.Allowed {
			t.Fatalf("cycle %d: second concurrent half-open probe must be blocked", cycle)
		}
		// Succeed validated turn -> closes breaker!
		if !s.RecordValidatedTurnSuccess(key, adm1.Generation, now.Add(time.Second)) {
			t.Fatalf("cycle %d: validated turn did not close half-open breaker", cycle)
		}
		s.ReleaseProbeLease(adm1.Lease)
		if !s.IsHealthy(key, now.Add(time.Second)) || s.ProbeBlockedForCandidates([]string{key}, now.Add(time.Second)) {
			t.Fatalf("cycle %d: breaker not fully healthy after recovery", cycle)
		}
		now = now.Add(time.Minute)
	}

	// RestoreCooldown restores unexpired cooldown with no active probe lease.
	restarted := NewBreakerSet()
	until := now.Add(4 * time.Minute)
	if !restarted.RestoreCooldown(key, until, string(ErrClassProviderTransient), now) {
		t.Fatal("RestoreCooldown returned false for unexpired deadline")
	}
	if got := restarted.OpenUntil(key, now); !got.Equal(until) {
		t.Fatalf("restored OpenUntil = %v, want %v", got, until)
	}
	if restarted.ProbeBlockedForCandidates([]string{key}, until.Add(time.Second)) {
		t.Fatal("restored cooldown must not carry over a dead-process probe lease")
	}
}

func TestScopedRetryAttributionOnModelSwitch(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	baseInput := func(candidates []string, attempts []AttemptSummary) Input {
		return Input{
			Now:              now,
			Settings:         store.WatchSettings{Debounce: 0, MaxRetries: 3, MaxRetriesSet: true, JobTimeout: 30 * time.Minute},
			Routes:           []store.RouteConfig{{Action: store.RouteActionReview}},
			RepoName:         "acme/app",
			Me:               "reviewer",
			Repo:             RepoScope{Watched: true, WriteReview: true},
			Pull:             &Observation{State: "open", Author: "alice", HeadSHA: "sha1", HeadSeenAt: now.Add(-time.Hour)},
			Attempts:         attempts,
			TargetCandidates: candidates,
		}
	}

	// T01: Attempt 1 failed on p1/model-a with explicit RetryNotBefore (+5m) scoped to p1/model-a.
	retryUntil := now.Add(5 * time.Minute)
	failedOnA := AttemptSummary{
		ID:             "att-1",
		Head:           "sha1",
		Trigger:        TriggerWatch,
		Retry:          0,
		Model:          "p1/model-a",
		Outcome:        state.OutcomeFailed,
		ErrorClass:     ErrClassProviderTransient,
		StartedAt:      now.Add(-2 * time.Minute),
		FinishedAt:     now.Add(-time.Minute),
		RetryNotBefore: retryUntil,
		RetryScope: &state.RetryScope{
			Kind: "endpoint",
			Endpoints: []state.EndpointRetryDeadline{{
				Model:      "p1/model-a",
				NotBefore:  retryUntil,
				ErrorClass: string(ErrClassProviderTransient),
			}},
		},
	}

	// Staying on p1/model-a MUST wait until retryUntil.
	dA := Decide(baseInput([]string{"p1/model-a"}, []AttemptSummary{failedOnA}))
	if dA.Action != ActionWait || dA.Reason != ReasonRetryBackoff || !dA.At.Equal(retryUntil) {
		t.Fatalf("same model A decision = %+v, want wait/retry_backoff until %v", dA, retryUntil)
	}

	// Switching same head to healthy p2/model-b MUST NOT inherit A's endpoint deadline,
	// while preserving total retry count (Retry == 1)!
	dB := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{failedOnA}))
	if dB.Action != ActionRun || dB.Retry != 1 {
		t.Fatalf("switched model B decision = %+v, want ActionRun with Retry=1", dB)
	}

	// Pool [A, B] takes earliest feasible candidate (B -> now!).
	dPool := Decide(baseInput([]string{"p1/model-a", "p2/model-b"}, []AttemptSummary{failedOnA}))
	if dPool.Action != ActionRun || dPool.Retry != 1 {
		t.Fatalf("pool [A,B] decision = %+v, want ActionRun with Retry=1", dPool)
	}

	// T02: Exhausted retries remain terminal even after switching to B!
	exhausted := failedOnA
	exhausted.Retry = 3
	dExhausted := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{exhausted}))
	if dExhausted.Action != ActionIdle || dExhausted.Reason != ReasonFailed {
		t.Fatalf("exhausted retries on B = %+v, want idle/failed", dExhausted)
	}

	// T02: User cancel remains terminal even after switching to B!
	canceled := AttemptSummary{
		ID: "att-c", Head: "sha1", Trigger: TriggerWatch, Outcome: state.OutcomeStopped, UserCanceled: true,
	}
	dCanceled := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{canceled}))
	if dCanceled.Action != ActionIdle || dCanceled.Reason != ReasonCanceled {
		t.Fatalf("user canceled on B = %+v, want idle/canceled", dCanceled)
	}

	// T02: Shared GitHub/PR failure still waits even after switching to B!
	ghFail := failedOnA
	ghFail.ErrorClass = ErrClassGitHubTransient
	ghFail.RetryScope = &state.RetryScope{Kind: "pr", PRNotBefore: retryUntil}
	dGH := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{ghFail}))
	if dGH.Action != ActionWait || dGH.Reason != ReasonRetryBackoff || !dGH.At.Equal(retryUntil) {
		t.Fatalf("PR-scoped GitHub failure on B = %+v, want wait/retry_backoff", dGH)
	}

	// T03: Legacy record without RetryScope:
	// - unambiguous concrete model attributes to that endpoint;
	// - ambiguous (empty model or @pool) conservatively preserves wait.
	legacyConcrete := failedOnA
	legacyConcrete.RetryScope = nil
	if d := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{legacyConcrete})); d.Action != ActionRun {
		t.Fatalf("legacy concrete A record should allow B, got %+v", d)
	}
	legacyAmbiguous := failedOnA
	legacyAmbiguous.RetryScope = nil
	legacyAmbiguous.Model = "@pool"
	if d := Decide(baseInput([]string{"p2/model-b"}, []AttemptSummary{legacyAmbiguous})); d.Action != ActionWait || !d.At.Equal(retryUntil) {
		t.Fatalf("legacy ambiguous @pool record must conservatively wait, got %+v", d)
	}
}
