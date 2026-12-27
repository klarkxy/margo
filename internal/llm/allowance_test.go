package llm

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const allowanceMessage = "ChatGPT: The usage limit has been reached (out of its allowance: not asked again before Jan 2 10:52 UTC+8)"

func TestAllowanceClassification(t *testing.T) {
	now := time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	reset := time.Date(2027, 1, 2, 2, 52, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, body string
		quota      bool
		until      time.Time
	}{
		{"gateway", `{"error":{"code":"usage_limit_reached","message":"` + allowanceMessage + `"}}`, true, reset},
		{"repeated plain text", "usage_limit_reached: " + allowanceMessage + " " + allowanceMessage, true, reset},
		{"type alone", `{"error":{"type":"usage_limit_reached","message":"ChatGPT: The usage limit has been reached"}}`, true, time.Time{}},
		{"nested code", `{"response":{"error":{"type":"rate_limit_error","code":"usage_limit_reached"}}}`, true, time.Time{}},
		{"outer code", `{"code":"usage_limit_reached","error":{"message":"Account restricted"}}`, true, time.Time{}},
		{"beyond redaction", `{"error":{"message":"` + strings.Repeat("x", 350) + " " + allowanceMessage + `"}}`, true, reset},
		{"ordinary", `{"error":{"code":"rate_limit_exceeded","message":"Too many requests"}}`, false, time.Time{}},
		{"short quota", `{"error":{"code":"usage_limit_reached","message":"Quota exceeded: requests per minute. Retry in 5s."}}`, false, time.Time{}},
		{"outer short metric", `{"metric":"requests_per_minute","error":{"code":"usage_limit_reached","message":"Temporarily busy"}}`, false, time.Time{}},
		{"truncated short hint", `{"error":{"type":"usage_limit_reached","message":"` + strings.Repeat("x", 350) + ` TPM exceeded"}}`, false, time.Time{}},
		{"quota wording with short rate", `{"error":{"code":"usage_limit_reached","message":"You exceeded your current quota: TPM exceeded."}}`, false, time.Time{}},
		{"mentioned code", `{"error":{"message":"Rate limit, see usage_limit_reached for details"}}`, false, time.Time{}},
		{"unrelated date", "Too many requests, not asked again before Jan 2 10:52 UTC+8", false, time.Time{}},
		{"generic window", "5-hour usage limit, current 5-hour window ends soon", false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newProviderHTTPError(429, nil, now, tc.body, "")
			if e.IsQuotaExhausted() != tc.quota || IsTransientError(e) == tc.quota || !IsFailoverEligibleError(e) {
				t.Fatalf("quota=%t transient=%t failover=%t", e.IsQuotaExhausted(), IsTransientError(e), IsFailoverEligibleError(e))
			}
			if !e.RetryAfterAt.Equal(tc.until) || e.RetryAfter != max(0, tc.until.Sub(now)) {
				t.Fatalf("delay=%v until=%v, want %v", e.RetryAfter, e.RetryAfterAt, tc.until)
			}
			if e.Body != SanitizeErrorBody(tc.body) {
				t.Fatal("changed redacted diagnostic")
			}
		})
	}
	if e := newProviderHTTPError(503, nil, now, allowanceMessage, ""); e.IsQuotaExhausted() || !e.Retryable() || e.RetryAfter > 0 {
		t.Fatal("unrelated status treated as allowance")
	}
}

func TestAllowanceResetRequiresPlausibleZonedTime(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		date string
		want time.Duration
	}{
		{"Jan 1 08:00 UTC+8", time.Hour},
		{"Jan 1 00:05 UTC-03:30", 4*time.Hour + 35*time.Minute},
		{"Dec 31 23:59 UTC", 59 * time.Minute},
		{"Dec 31 22:59 UTC", 0},
		{"Jan 1 08:00", 0},
		{"Jan 1 08:00 UTC+88", 0},
		{"Jan 1 08:00 UTC+8:90", 0},
		{"Jan 20 08:00 UTC+14.5", 0},
		{"Jan 20 08:00 UTC-03.5", 0},
		{"Jan 20 08:00 UTC+05:30.5", 0},
		{"Jan 20 08:00 UTC+14:01", 0},
		{"Jan 20 08:00 UTC+14.", maxAllowanceDelay},
		{"Jan 1 08:00 UTC+8. Try later", time.Hour},
		{"Jan 1 05:00 UTC+05:30", 30 * time.Minute},
		{"Jan 1 25:00 UTC+8", 0},
		{"Feb 30 10:00 UTC", 0},
		{"Dec 30 10:00 UTC", 0},
		{"Jan 20 08:00 UTC+8", 7 * 24 * time.Hour},
		{"Jan 10 00:05 UTC", 7 * 24 * time.Hour},
		{"Jan 7 23:00 UTC", 7 * 24 * time.Hour},
		{"Dec 31 23:59 UTC+8", 0}, // already January in the gateway's zone
		{"Jan 1 07:00 UTC+8", 0},  // exactly now
		{"Jan 1 06:59 UTC+8", 0},
	} {
		t.Run(tc.date, func(t *testing.T) {
			body := "usage_limit_reached: (out of its allowance: not asked again before " + tc.date + ")"
			e := newProviderHTTPError(429, nil, now, body, "")
			if !e.IsQuotaExhausted() || e.RetryAfter != tc.want {
				t.Fatalf("quota=%t delay=%v, want %v", e.IsQuotaExhausted(), e.RetryAfter, tc.want)
			}
		})
	}
}

func TestAllowanceDeadlineWithRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	header := http.Header{"Retry-After": {"30"}}
	e := newProviderHTTPError(429, header, now, allowanceMessage, "")
	if want := time.Date(2027, 1, 2, 2, 52, 0, 0, time.UTC); !e.QuotaResetAt(now).Equal(want) || e.Retryable() {
		t.Fatalf("short header hid explicit reset: %v", e.QuotaResetAt(now))
	}
	for _, body := range []string{
		`{"error":{"type":"usage_limit_reached","message":"ChatGPT: The usage limit has been reached"}}`,
		"usage_limit_reached: out of its allowance: not asked again before Dec 26 21:09 UTC",
		"usage_limit_reached: out of its allowance: not asked again before Jan 2 10:52 UTC+88",
	} {
		undated := newProviderHTTPError(429, header, now, body, "")
		if !undated.IsQuotaExhausted() || !undated.QuotaResetAt(now).IsZero() {
			t.Errorf("short header replaced quota fallback for %q: %v", body, undated.QuotaResetAt(now))
		}
	}
	// An elapsed generic header must still leave the breaker its fallback.
	undated := newProviderHTTPError(429, http.Header{"Retry-After": {"1200"}}, now, "usage_limit_reached", "")
	if until := undated.QuotaResetAt(now.Add(21 * time.Minute)); !until.IsZero() {
		t.Errorf("expired header suppressed the quota fallback: %v", until)
	}
	billing := newProviderHTTPError(429, header, now, "insufficient_quota: out of credits", "")
	if !billing.IsQuotaExhausted() || !billing.QuotaResetAt(now).IsZero() {
		t.Fatal("a brief header shortened the existing billing cooldown")
	}
	ordinary := newProviderHTTPError(429, header, now, "Rate limit exceeded: 5 requests per minute", "")
	if !ordinary.Retryable() || ordinary.RetryAfter != 30*time.Second || !ordinary.QuotaResetAt(now).IsZero() {
		t.Fatal("changed ordinary Retry-After")
	}
}

func TestAllowanceInStream(t *testing.T) {
	for _, field := range []string{"type", "code"} {
		err := chatStreamError(`{"error":{"`+field+`":"usage_limit_reached","message":"limit reached for sk-test-secret"}}`, "sk-test-secret")
		var status *HTTPError
		if !errors.As(err, &status) || status.StatusCode != http.StatusTooManyRequests || !status.IsQuotaExhausted() ||
			IsTransientError(err) || !IsFailoverEligibleError(err) || strings.Contains(err.Error(), "sk-test-secret") {
			t.Fatalf("stream %s lost quota or exposed secret", field)
		}
	}
}
