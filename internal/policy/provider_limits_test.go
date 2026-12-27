package policy

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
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
