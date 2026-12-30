package policy

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

func TestAuthResponsesAreOrderedAndIndependentOfReviewResults(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const model = "p/model"
	set.RecordAuth(model, false, at)
	set.RecordReviewSuccess(model)
	if got := set.OpenUntil(model, at); !got.Equal(at.Add(DefaultAuthCooldown)) {
		t.Fatalf("review without a request cleared login cooldown: %v", got)
	}
	set.RecordAuth(model, false, at.Add(2*time.Minute))
	set.RecordAuth(model, true, at.Add(time.Minute))
	if got := set.OpenUntil(model, at.Add(2*time.Minute)); !got.Equal(at.Add(6 * time.Minute)) {
		t.Fatalf("stale success cleared newer failure: %v", got)
	}
	set.RecordAuth(model, true, at.Add(3*time.Minute))
	set.RecordAuth(model, false, at.Add(2*time.Minute))
	if !set.IsHealthy(model, at.Add(3*time.Minute)) {
		t.Fatal("stale failure reopened a recovered endpoint")
	}
	set.RecordAuth(model, false, at.Add(4*time.Minute))
	if got := set.OpenUntil(model, at.Add(4*time.Minute)); !got.Equal(at.Add(6 * time.Minute)) {
		t.Fatalf("successful request did not reset authentication streak: %v", got)
	}

	set.RecordRateLimit(model, at.Add(4*time.Minute), 5*time.Minute)
	set.RecordAuth(model, true, at.Add(5*time.Minute))
	if got := set.OpenUntil(model, at.Add(5*time.Minute)); !got.Equal(at.Add(9 * time.Minute)) {
		t.Fatalf("authentication reset changed rate limit: %v", got)
	}
	set.Record("other", ErrClassProviderQuota, at)
	set.RecordAuth("other", true, at.Add(time.Minute))
	if got := set.OpenUntil("other", at.Add(time.Minute)); !got.Equal(at.Add(DefaultQuotaCooldown)) {
		t.Fatalf("authentication reset changed quota: %v", got)
	}
}

func TestEndpointCooldownForLoginAndLongUsageWindow(t *testing.T) {
	at := testNow
	auth := &llm.HTTPError{StatusCode: 401}
	if ClassifyError(auth) != ErrClassProviderRejected || auth.Retryable() {
		t.Fatal("a rejected login must still end that request")
	}
	set := NewBreakerSet()
	for _, tc := range []struct {
		key      string
		err      error
		cooldown time.Duration
	}{
		{"login", fmt.Errorf("request: %w", auth), DefaultAuthCooldown},
		{"joined", errors.Join(&llm.HTTPError{StatusCode: 400}, auth), DefaultAuthCooldown},
		{"rate", errors.Join(auth, &llm.HTTPError{StatusCode: 429, RetryAfter: 4 * time.Minute}), 4 * time.Minute},
		{"quota", errors.Join(auth, &llm.HTTPError{StatusCode: 429, Body: "credits exhausted"}), DefaultQuotaCooldown},
		{"balance", errors.Join(auth, &llm.HTTPError{StatusCode: 402, Body: "Insufficient Balance"}), DefaultQuotaCooldown},
		{"paid feature", &llm.HTTPError{StatusCode: 402, Body: "requires a premium feature"}, 0},
		{"window", &llm.HTTPError{StatusCode: 429, Body: "5-hour usage limit. Quota resets when the current 5-hour window ends."}, MaxRateLimitCooldown},
		{"badrequest", &llm.HTTPError{StatusCode: 400}, 0},
		{"forbidden", &llm.HTTPError{StatusCode: 403}, 0},
		{"notfound", &llm.HTTPError{StatusCode: 404}, 0},
	} {
		key := "provider/" + tc.key
		set.RecordError(key, tc.err, ClassifyError(tc.err), at)
		var want time.Time
		if tc.cooldown > 0 {
			want = at.Add(tc.cooldown)
		}
		if got := set.OpenUntil(key, at); !got.Equal(want) || !set.IsHealthy(key, at.Add(tc.cooldown)) {
			t.Fatalf("%s open until %v, want %v", key, got, want)
		}
	}
	set.RecordError("provider/login", auth, ErrClassProviderRejected, at)
	set.Record("provider/login", "", at.Add(time.Second))
	if !set.IsHealthy("provider/login", at.Add(time.Second)) {
		t.Fatal("successful manual request should clear cooldown")
	}
}

func TestEvidenceGated403ClassificationInPolicy(t *testing.T) {
	at := testNow
	set := NewBreakerSet()
	for _, tc := range []struct {
		name     string
		err      *llm.HTTPError
		want     ErrorClass
		cooldown time.Duration
	}{
		{"bare_403", &llm.HTTPError{StatusCode: 403}, ErrClassProviderRejected, 0},
		{"bare_billing_error", &llm.HTTPError{StatusCode: 403, Body: `{"error":{"type":"billing_error","code":"billing_error","message":"payment method invalid"}}`}, ErrClassProviderRejected, 0},
		{"permission_content_policy", &llm.HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","code":"content_policy_violation","message":"insufficient user balance"}}`}, ErrClassProviderRejected, 0},
		{"explicit_balance_403", &llm.HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`}, ErrClassProviderQuota, DefaultQuotaCooldown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := ClassifyError(tc.err)
			if class != tc.want {
				t.Fatalf("ClassifyError = %s, want %s", class, tc.want)
			}
			ep := "p/" + tc.name
			set.RecordError(ep, tc.err, class, at)
			var wantUntil time.Time
			if tc.cooldown > 0 {
				wantUntil = at.Add(tc.cooldown)
			}
			if got := set.OpenUntil(ep, at); !got.Equal(wantUntil) {
				t.Fatalf("OpenUntil = %v, want %v", got, wantUntil)
			}
		})
	}
}

func TestAuthoritativeScheduledResetHonoredUpTo7DaysWithout10mClamp(t *testing.T) {
	at := testNow
	reset6h := at.Add(6 * time.Hour)
	err6h := &llm.HTTPError{
		StatusCode:    429,
		Body:          "usage exceeds frequency limit, will reset at " + reset6h.Format(time.DateTime) + " UTC",
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  reset6h,
		ExplicitReset: true,
	}

	set := NewBreakerSet()
	set.RecordError("p1/limited", err6h, ClassifyError(err6h), at)
	if got := set.OpenUntil("p1/limited", at); !got.Equal(reset6h) {
		t.Fatalf("6h explicit reset OpenUntil = %v, want %v (must not clamp to 10m)", got, reset6h)
	}
	// Pool backup remains immediately eligible while primary waits 6h.
	if got := set.OpenUntilForCandidates([]string{"p1/limited", "p2/healthy"}, at); !got.IsZero() {
		t.Fatalf("healthy backup blocked by limited primary: %v", got)
	}
	// ProviderRetryTime honors the full 6h scheduled reset even through ReportedLimitError.
	reported := &review.ReportedLimitError{Err: err6h}
	if due := ProviderRetryTime(ClassifyError(reported), reported, 0, at); !due.Equal(reset6h) {
		t.Fatalf("ProviderRetryTime(ReportedLimitError 6h) = %v, want %v", due, reset6h)
	}
	// Decide honors the full 6h reset via ActionWait across restart reconstruction.
	in := baseInput()
	in.Now = at.Add(15 * time.Minute)
	in.Attempts = []AttemptSummary{{
		ID:             "a1",
		Head:           in.Pull.HeadSHA,
		Trigger:        TriggerWatch,
		Outcome:        state.OutcomeFailed,
		ErrorClass:     ErrClassProviderTransient,
		StartedAt:      at.Add(-time.Minute),
		FinishedAt:     at,
		RetryNotBefore: reset6h,
	}}
	d := Decide(in)
	if d.Action != ActionWait || d.Reason != ReasonRetryBackoff || !d.At.Equal(reset6h) {
		t.Fatalf("Decide did not honor 6h RetryNotBefore via ActionWait: %+v", d)
	}

	// Far-future explicit reset caps at 7d (llm.MaxAllowanceDelay).
	err30d := &llm.HTTPError{
		StatusCode:    429,
		RetryAfter:    30 * 24 * time.Hour,
		RetryAfterAt:  at.Add(30 * 24 * time.Hour),
		ExplicitReset: true,
	}
	set.RecordError("p1/capped", err30d, ClassifyError(err30d), at)
	if got := set.OpenUntil("p1/capped", at); !got.Equal(at.Add(llm.MaxAllowanceDelay)) {
		t.Fatalf("30d explicit reset OpenUntil = %v, want 7d cap %v", got, at.Add(llm.MaxAllowanceDelay))
	}

	// Non-429 retryable 503 with long Retry-After stays bounded by MaxRateLimitCooldown
	// so persisted RetryNotBefore stays consistent with breaker cooldown semantics.
	err503 := &llm.HTTPError{
		StatusCode:    503,
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  reset6h,
		ExplicitReset: true,
	}
	if due := ProviderRetryTime(ClassifyError(err503), err503, 0, at); !due.Equal(at.Add(MaxRateLimitCooldown)) {
		t.Fatalf("503 long Retry-After ProviderRetryTime = %v, want %v", due, at.Add(MaxRateLimitCooldown))
	}
}

func TestBreakerGenerationGuardAndAuthoritativeResetProtection(t *testing.T) {
	at := testNow
	const ep = "p1/model"
	set := NewBreakerSet()

	// Capture generation before outage (admitted at gen 0).
	staleGen := set.Generation(ep)
	if staleGen != 0 {
		t.Fatalf("initial generation = %d, want 0", staleGen)
	}

	// Concurrent failure opens quota breaker and advances generation.
	quotaErr := &llm.HTTPError{StatusCode: 403, Body: "Insufficient user balance"}
	if !set.RecordLimit(ep, quotaErr, at) {
		t.Fatal("expected live quota limit to change availability")
	}
	currentGen := set.Generation(ep)
	if currentGen <= staleGen {
		t.Fatalf("generation did not advance: stale=%d current=%d", staleGen, currentGen)
	}

	// Stale success from older generation must be ignored.
	if set.RecordReviewSuccessForGeneration(ep, staleGen, at.Add(time.Minute)) {
		t.Fatal("stale-generation success reported breaker change")
	}
	if got := set.OpenUntil(ep, at.Add(time.Minute)); !got.Equal(at.Add(DefaultQuotaCooldown)) {
		t.Fatalf("stale success wiped out breaker: OpenUntil = %v", got)
	}

	// Same-generation success clears non-authoritative undated quota breaker.
	if !set.RecordReviewSuccessForGeneration(ep, currentGen, at.Add(2*time.Minute)) {
		t.Fatal("same-generation success should clear undated quota breaker")
	}
	if !set.IsHealthy(ep, at.Add(2*time.Minute)) {
		t.Fatal("endpoint should be healthy after same-generation recovery")
	}

	// Unexpired authoritative scheduled reset must NEVER be cleared by success.
	resetAt := at.Add(6 * time.Hour)
	schedErr := &llm.HTTPError{
		StatusCode:    429,
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  resetAt,
		ExplicitReset: true,
	}
	if !set.RecordLimit(ep, schedErr, at.Add(3*time.Minute)) {
		t.Fatal("expected live scheduled reset to open breaker")
	}
	schedGen := set.Generation(ep)
	if set.RecordReviewSuccessForGeneration(ep, schedGen, at.Add(time.Hour)) {
		t.Fatal("success must not clear unexpired authoritative reset")
	}
	if got := set.OpenUntil(ep, at.Add(time.Hour)); !got.Equal(resetAt) {
		t.Fatalf("authoritative reset altered by early success: got %v want %v", got, resetAt)
	}
	// Once past resetAt, same-generation probe success closes the breaker cleanly.
	if !set.RecordReviewSuccessForGeneration(ep, schedGen, resetAt.Add(time.Second)) {
		t.Fatal("post-reset probe success should close half-open breaker")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, resetAt.Add(time.Second)) || !set.IsHealthy(ep, resetAt.Add(time.Second)) {
		t.Fatal("post-reset recovery did not close breaker")
	}

	// Generations snapshot includes existing breakers outside the initial candidate
	// list so dynamic route re-resolution still matches its true admission generation.
	const otherEp = "p2/rerouted"
	set.Record(otherEp, ErrClassProviderQuota, at)
	gens := set.Generations([]string{ep})
	if gens[otherEp] != set.Generation(otherEp) || gens[otherEp] == 0 {
		t.Fatalf("Generations omitted existing breaker %s: got %d want %d", otherEp, gens[otherEp], set.Generation(otherEp))
	}
}

func TestDelayedDuplicateSettlementDoesNotResurrectExpiredResetOrQuota(t *testing.T) {
	at := testNow
	const ep = "p1/model"
	set := NewBreakerSet()

	// Live quota reported at t0; expires at t0+20m.
	quotaErr := &llm.HTTPError{StatusCode: 403, Body: "Insufficient user balance"}
	set.RecordLimit(ep, quotaErr, at)
	reportedQuota := &review.ReportedLimitError{Err: quotaErr}

	// Delayed settlement arrives at t0+25m (after original cooldown expired).
	late := at.Add(25 * time.Minute)
	set.RecordError(ep, reportedQuota, ClassifyError(reportedQuota), late)
	if !set.IsHealthy(ep, late) {
		t.Fatalf("delayed ReportedLimitError resurrected expired quota cooldown until %v", set.OpenUntil(ep, late))
	}

	// Delayed duplicate settlement of an already-expired dated quota error.
	const epDated = "p1/dated"
	datedQuota := &llm.HTTPError{
		StatusCode:    429,
		Body:          "usage_limit_reached",
		RetryAfter:    2 * time.Minute,
		RetryAfterAt:  at.Add(2 * time.Minute),
		ExplicitReset: true,
	}
	set.RecordError(epDated, datedQuota, ErrClassProviderQuota, at.Add(5*time.Minute))
	if !set.IsHealthy(epDated, at.Add(5*time.Minute)) {
		t.Fatalf("expired dated quota synthesized fresh cooldown until %v", set.OpenUntil(epDated, at.Add(5*time.Minute)))
	}

	// Delayed settlement of ReportedLimitError 429 must not double-count into transient failures.
	rlErr := &llm.HTTPError{StatusCode: 429, RetryAfter: 30 * time.Second, RetryAfterAt: late.Add(30 * time.Second), ExplicitReset: true}
	set.RecordLimit(ep, rlErr, late)
	reportedRL := &review.ReportedLimitError{Err: rlErr}
	genAfterLive := set.Generation(ep)
	set.RecordError(ep, reportedRL, ClassifyError(reportedRL), late.Add(time.Minute))
	if set.Generation(ep) != genAfterLive {
		t.Fatalf("delayed ReportedLimitError 429 double-counted (gen %d -> %d)", genAfterLive, set.Generation(ep))
	}
	if !set.IsHealthy(ep, late.Add(time.Minute)) {
		t.Fatalf("delayed ReportedLimitError 429 resurrected expired cooldown until %v", set.OpenUntil(ep, late.Add(time.Minute)))
	}

	// Joined wrapped ReportedLimitError 429s (as produced by direction/endpoint wrappers)
	// must not double-count or advance generation, while an independent 502 in the same
	// joined error must still record its transient failure.
	const epWrapped = "p1/wrapped"
	rl429 := &llm.HTTPError{StatusCode: 429, RetryAfter: 30 * time.Second, RetryAfterAt: late.Add(30 * time.Second), ExplicitReset: true}
	set.RecordLimit(epWrapped, rl429, late)
	genWrapped := set.Generation(epWrapped)
	wrappedJoined := errors.Join(
		fmt.Errorf("direction 1: %w", &review.ReportedLimitError{Err: rl429}),
		&review.EndpointError{Endpoint: epWrapped, Err: &review.ReportedLimitError{Err: rl429}},
	)
	set.RecordError(epWrapped, wrappedJoined, ClassifyError(wrappedJoined), late.Add(time.Minute))
	if set.Generation(epWrapped) != genWrapped {
		t.Fatalf("wrapped ReportedLimitError 429s double-counted (gen %d -> %d)", genWrapped, set.Generation(epWrapped))
	}
	if !set.IsHealthy(epWrapped, late.Add(time.Minute)) {
		t.Fatalf("wrapped ReportedLimitError 429s reopened expired cooldown until %v", set.OpenUntil(epWrapped, late.Add(time.Minute)))
	}

	withIndependent502 := errors.Join(
		fmt.Errorf("direction 1: %w", &review.ReportedLimitError{Err: rl429}),
		fmt.Errorf("direction 2: %w", &llm.HTTPError{StatusCode: 502, Body: "bad gateway"}),
	)
	set.RecordError(epWrapped, withIndependent502, ClassifyError(withIndependent502), late.Add(2*time.Minute))
	if set.Generation(epWrapped) != genWrapped+1 {
		t.Fatalf("independent 502 alongside wrapped ReportedLimitError not recorded (gen=%d, want %d)", set.Generation(epWrapped), genWrapped+1)
	}
}
