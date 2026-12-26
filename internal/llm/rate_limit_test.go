package llm

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestStreamEndpointSignalsMatchRetryAndFailover(t *testing.T) {
	for _, tc := range []struct {
		code, typ    string
		status       int
		quota, retry bool
	}{
		{"invalid_api_key", "authentication_error", 401, false, false},
		{"401", "", 401, false, false},
		{"model_not_found", "invalid_request_error", 404, false, false},
		{"credits_exhausted", "rate_limit_error", 429, true, false},
		{"429", "insufficient_quota", 429, true, false},
		{"", "rate_limit_error", 429, false, true},
		{"context_length_exceeded", "invalid_request_error", 0, false, false},
		{"content_policy_violation", "permission_error", 0, false, false},
	} {
		err := newStreamError("provider stream error", tc.typ, tc.code, "upstream rejection", "", "upstream rejection")
		var status *HTTPError
		if errors.As(err, &status) != (tc.status != 0) || status != nil && (status.StatusCode != tc.status || status.IsQuotaExhausted() != tc.quota) ||
			IsTransientError(err) != tc.retry || IsFailoverEligibleError(err) != (tc.status != 0) || err.Error() != "provider stream error: upstream rejection" {
			t.Fatalf("signal %+v: %+v, status=%+v", tc, err, status)
		}
	}
}

func TestUsageWindowRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	const reset = "usage exceeds frequency limit, but don't worry, your usage will reset at 2026-12-26 11:03:51 UTC+8"
	const window = "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."
	for _, tc := range []struct {
		name, body, header string
		status             int
		want               time.Duration
		longWindow         bool
	}{
		{"explicit", reset, "", 429, time.Hour + 3*time.Minute + 51*time.Second, false},
		{"nested", `{"error":{"message":"Your quota will reset at 2026-12-25 23:00:30 UTC-03:00."}}`, "", 429, 30 * time.Second, false},
		{"utc", "Your usage will reset at 2026-12-26 02:03:00 UTC.", "", 429, 3 * time.Minute, false},
		{"header wins", reset, "7", 429, 7 * time.Second, false},
		{"window", window, "", 429, 0, true},
		{"header on window", window, "3", 429, 3 * time.Second, false},
		{"short throttle", "Rate limit exceeded: 5 requests per minute", "", 429, 0, false},
		{"invalid", "Your usage will reset at 2026-12-26 11:03:51 UTC+88", "", 429, 0, false},
		{"missing zone", "Your usage will reset at 2026-12-26 11:03:51", "", 429, 0, false},
		{"past", "Your usage will reset at 2026-12-26 08:00:00 UTC+8", "", 429, 0, false},
		{"wrong status", reset, "", 503, 0, false},
		{"billing", "credits exhausted. " + reset, "", 429, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if !strings.HasPrefix(body, "{") {
				b, _ := json.Marshal(map[string]string{"message": body})
				body = string(b)
			}
			e := &HTTPError{StatusCode: tc.status, Body: SanitizeErrorBody(body)}
			e.setLimits(http.Header{"Retry-After": {tc.header}}, now, body)
			wantAt := time.Time{}
			if tc.want > 0 {
				wantAt = now.Add(tc.want)
			}
			if e.RetryAfter != tc.want || !e.RetryAfterAt.Equal(wantAt) || e.UsageWindowLimited() != tc.longWindow {
				t.Fatalf("retry after %v at %v, long window %v (body %q)", e.RetryAfter, e.RetryAfterAt, e.UsageWindowLimited(), e.Body)
			}
		})
	}
}
