package policy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestAllowanceBreakerPreservesResponseDeadline(t *testing.T) {
	now := time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	quota := func(d time.Duration) *llm.HTTPError {
		return &llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached", RetryAfter: d, RetryAfterAt: now.Add(d)}
	}
	const endpoint = "a/model"
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"dated", fmt.Errorf("survey: %w", quota(6*24*time.Hour)), 6 * 24 * time.Hour},
		{"capped", quota(90 * 24 * time.Hour), 7 * 24 * time.Hour},
		{"nearly due", quota(3 * time.Minute), 3 * time.Minute},
		{"already due", quota(time.Minute), 0},
		{"no date", quota(0), 2*time.Minute + DefaultQuotaCooldown},
		{"joined", errors.Join(&llm.HTTPError{StatusCode: 503}, quota(2*time.Hour), quota(45*time.Minute)), 2 * time.Hour},
		{"tiny hint", &llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached", RetryAfter: time.Millisecond}, 2*time.Minute + MinRateLimitCooldown},
		{"expired and throttled", errors.Join(quota(time.Minute), &llm.HTTPError{StatusCode: 429}), 2*time.Minute + DefaultRateLimitCooldown},
		{"expired and undated", errors.Join(quota(time.Minute), quota(0)), 2*time.Minute + DefaultQuotaCooldown},
		{"short limit", &llm.HTTPError{StatusCode: 429, Body: "rate_limit_exceeded", RetryAfter: 24 * time.Hour}, 2*time.Minute + MaxRateLimitCooldown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := NewBreakerSet()
			at := now.Add(2 * time.Minute)
			set.RecordError(endpoint, tc.err, ClassifyError(tc.err), at)
			var want time.Time
			if tc.want > 0 {
				want = now.Add(tc.want)
			}
			if got := set.OpenUntil(endpoint, at); !got.Equal(want) || !set.IsHealthy(endpoint, now.Add(tc.want)) {
				t.Fatalf("open until %v, want %v and healthy on expiry", got, want)
			}
		})
	}
}

func TestAllowanceDoesNotShortenOrSpreadAcrossPool(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	pool := []string{"a/primary", "a/backup"}
	err := &llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached", RetryAfter: 5 * time.Hour}
	set.RecordError(pool[0], err, ClassifyError(err), at)
	set.RecordError(pool[0], &llm.HTTPError{StatusCode: 429}, ErrClassProviderTransient, at.Add(time.Minute))
	if !set.OpenUntilForCandidates(pool, at).IsZero() || !set.IsHealthy(pool[1], at) {
		t.Fatal("healthy model in the same provider should remain available")
	}
	set.RecordRateLimit(pool[1], at, 3*time.Minute)
	if got := set.OpenUntilForCandidates(pool, at); !got.Equal(at.Add(3 * time.Minute)) {
		t.Fatalf("all members cooling down, next available at %v", got)
	}
	if got := set.OpenUntil(pool[0], at); !got.Equal(at.Add(5 * time.Hour)) {
		t.Fatalf("later brief throttle shortened allowance: %v", got)
	}
	set.Record(pool[0], "", at.Add(4*time.Minute))
	if !set.IsHealthy(pool[0], at.Add(4*time.Minute)) {
		t.Fatal("new successful request should clear cooldown")
	}
}

func TestAllowanceBreakerFromProviderResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		const label = "out of its allowance: not asked again before "
		reset := func(d time.Duration) string { return label + now.Add(d).Format("Jan 2 15:04 UTC") }
		for _, tc := range []struct {
			name, message, header string
			want                  time.Duration // measured from receipt, including delayed reporting
		}{
			{"no date", "ChatGPT: The usage limit has been reached", "30", 2*time.Minute + DefaultQuotaCooldown},
			{"invalid date", label + "Feb 30 10:52 UTC", "1", 2*time.Minute + DefaultQuotaCooldown},
			{"expired date", reset(-time.Minute), "30", 2*time.Minute + DefaultQuotaCooldown},
			{"short reset", reset(3 * time.Minute), "30", 3 * time.Minute},
			{"elapsed reset", reset(time.Minute), "30", 0},
			{"long reset", reset(10 * 24 * time.Hour), "30", 7 * 24 * time.Hour},
			{"long reset without header", reset(10 * 24 * time.Hour), "", 7 * 24 * time.Hour},
			{"below fallback", "Usage limit reached", "1199", 2*time.Minute + DefaultQuotaCooldown},
			{"at fallback", "Usage limit reached", "1200", 2*time.Minute + DefaultQuotaCooldown},
			{"just over fallback", "Usage limit reached", "1201", 2*time.Minute + DefaultQuotaCooldown},
			{"invalid zone", reset(10*24*time.Hour) + "+14.5", "", 2*time.Minute + DefaultQuotaCooldown},
			{"expired date at fallback", reset(-time.Minute), "1200", 2*time.Minute + DefaultQuotaCooldown},
			{"explicit at fallback", reset(20 * time.Minute), "1200", 20 * time.Minute},
			{"one second beyond delayed fallback", "Usage limit reached", "1321", 22*time.Minute + time.Second},
			{"longer header", "Usage limit reached", "3600", time.Hour},
			{"long header", "Usage limit reached", "864000", 7 * 24 * time.Hour},
		} {
			client := llm.Client{
				Provider:   llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://provider.invalid", APIKey: "test-key"},
				HTTPClient: &http.Client{Transport: allowanceResponse{header: tc.header, message: tc.message}},
			}
			var failure error
			for _, err := range client.Stream(t.Context(), llm.Request{Model: "test", Messages: []llm.Message{llm.TextMessage("user", "test")}}) {
				if err != nil {
					failure = err
				}
			}
			class := ClassifyError(failure)
			if class != ErrClassProviderQuota || llm.IsTransientError(failure) {
				t.Fatalf("%s: wrong classification: %v", tc.name, failure)
			}
			set := NewBreakerSet()
			at := now.Add(2 * time.Minute)
			set.RecordError("p/model", failure, class, at)
			var want time.Time
			if tc.want > 0 {
				want = now.Add(tc.want)
			}
			if got := set.OpenUntil("p/model", at); !got.Equal(want) {
				t.Errorf("%s: open until %v, want %v", tc.name, got, want)
			}
		}
	})
}

type allowanceResponse struct{ header, message string }

func (r allowanceResponse) RoundTrip(*http.Request) (*http.Response, error) {
	body := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":%q}}`, r.message)
	return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {r.header}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}
