package llm

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAllowanceClassification(t *testing.T) {
	now := time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, body string
		quota      bool
	}{
		{"code", `{"error":{"code":"usage_limit_reached","message":"The usage limit has been reached"}}`, true},
		{"plain text", "usage_limit_reached: The usage limit has been reached", true},
		{"type alone", `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`, true},
		{"nested code", `{"response":{"error":{"type":"rate_limit_error","code":"usage_limit_reached"}}}`, true},
		{"outer code", `{"code":"usage_limit_reached","error":{"message":"Account restricted"}}`, true},
		{"ordinary", `{"error":{"code":"rate_limit_exceeded","message":"Too many requests"}}`, false},
		{"short quota", `{"error":{"code":"usage_limit_reached","message":"Quota exceeded: requests per minute. Retry in 5s."}}`, false},
		{"outer short metric", `{"metric":"requests_per_minute","error":{"code":"usage_limit_reached","message":"Temporarily busy"}}`, false},
		{"truncated short hint", `{"error":{"type":"usage_limit_reached","message":"` + strings.Repeat("x", 350) + ` TPM exceeded"}}`, false},
		{"quota wording with short rate", `{"error":{"code":"usage_limit_reached","message":"You exceeded your current quota: TPM exceeded."}}`, false},
		{"mentioned code", `{"error":{"message":"Rate limit, see usage_limit_reached for details"}}`, false},
		{"generic window", "5-hour usage limit, current 5-hour window ends soon", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newProviderHTTPError(429, nil, now, tc.body, "")
			if e.IsQuotaExhausted() != tc.quota || IsTransientError(e) == tc.quota || !IsFailoverEligibleError(e) {
				t.Fatalf("quota=%t transient=%t failover=%t", e.IsQuotaExhausted(), IsTransientError(e), IsFailoverEligibleError(e))
			}
			if e.Body != SanitizeErrorBody(tc.body) {
				t.Fatal("changed redacted diagnostic")
			}
		})
	}
	if e := newProviderHTTPError(503, nil, now, "usage_limit_reached", ""); e.IsQuotaExhausted() || !e.Retryable() || e.RetryAfter > 0 {
		t.Fatal("unrelated status treated as quota limit")
	}
}

func TestUsageResetRequiresPlausibleZonedTime(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		date string
		want time.Duration
	}{
		{"2027-01-01 08:00:00 UTC+8", time.Hour},
		{"2027-01-01 00:05:00 UTC-03:30", 4*time.Hour + 35*time.Minute},
		{"2026-12-31 23:59:00 UTC", 59 * time.Minute},
		{"2026-12-31 22:59:00 UTC", 0},
		{"2027-01-01 08:00:00", 0},
		{"2027-01-01 08:00:00 UTC+88", 0},
		{"2027-01-01 08:00:00 UTC+8:90", 0},
		{"2027-01-01 08:00:00 UTC+14.5", 0},
		{"2027-01-01 08:00:00 UTC-03.5", 0},
		{"2027-01-01 08:00:00 UTC+05:30.5", 0},
		{"2027-01-01 08:00:00 UTC+14:01", 0},
		{"2027-01-01 08:00:00 UTC+8. Try later", time.Hour},
		{"2027-01-01 05:00:00 UTC+05:30", 30 * time.Minute},
		{"2027-01-01 25:00:00 UTC+8", 0},
		{"2027-02-30 10:00:00 UTC", 0},
		{"2026-12-30 10:00:00 UTC", 0},
		{"2027-01-01 07:00:00 UTC+8", 0}, // exactly now
		{"2027-01-01 06:59:00 UTC+8", 0},
	} {
		t.Run(tc.date, func(t *testing.T) {
			body := "Rate limited: usage will reset at " + tc.date
			e := newProviderHTTPError(429, nil, now, body, "")
			if e.IsQuotaExhausted() || e.RetryAfter != tc.want {
				t.Fatalf("quota=%t delay=%v, want %v", e.IsQuotaExhausted(), e.RetryAfter, tc.want)
			}
		})
	}
}

func TestAllowanceDeadlineWithRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 21, 10, 0, 0, time.UTC)
	shortHeader := http.Header{"Retry-After": {"30"}}
	longHeader := http.Header{"Retry-After": {"3600"}}
	long := newProviderHTTPError(429, longHeader, now, `{"error":{"code":"usage_limit_reached","message":"The usage limit has been reached"}}`, "")
	if want := now.Add(time.Hour); !long.QuotaResetAt(now).Equal(want) || long.Retryable() {
		t.Fatalf("long header reset = %v, want %v", long.QuotaResetAt(now), want)
	}
	capped := newProviderHTTPError(429, http.Header{"Retry-After": {"99999999"}}, now, "usage_limit_reached", "")
	if want := now.Add(maxAllowanceDelay); !capped.QuotaResetAt(now).Equal(want) {
		t.Fatalf("capped header reset = %v, want %v", capped.QuotaResetAt(now), want)
	}
	undated := newProviderHTTPError(429, shortHeader, now, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`, "")
	if !undated.IsQuotaExhausted() || !undated.QuotaResetAt(now).IsZero() {
		t.Errorf("short header replaced quota fallback: %v", undated.QuotaResetAt(now))
	}
	// An elapsed generic header must still leave the breaker its fallback.
	elapsed := newProviderHTTPError(429, http.Header{"Retry-After": {"1200"}}, now, "usage_limit_reached", "")
	if until := elapsed.QuotaResetAt(now.Add(21 * time.Minute)); !until.IsZero() {
		t.Errorf("expired header suppressed the quota fallback: %v", until)
	}
	billing := newProviderHTTPError(429, shortHeader, now, "insufficient_quota: out of credits", "")
	if !billing.IsQuotaExhausted() || !billing.QuotaResetAt(now).IsZero() {
		t.Fatal("a brief header shortened the existing billing cooldown")
	}
	ordinary := newProviderHTTPError(429, shortHeader, now, "Rate limit exceeded: 5 requests per minute", "")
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
