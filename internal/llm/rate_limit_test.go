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
		{"intermediate words", "usage exceeds frequency limit, please wait, will reset at 2026-12-26 11:03:51 UTC+8", "", 429, time.Hour + 3*time.Minute + 51*time.Second, false},
		{"resets at clause", "Your usage limit has been reached and resets at 2026-12-26 11:03:51 UTC+8.", "", 429, time.Hour + 3*time.Minute + 51*time.Second, false},
		{"quota exceeded resets at", "quota exceeded, resets at 2026-12-26 08:30:00 UTC+05:30", "", 429, time.Hour, false},
		{"cross sentence rejected", "Your quota tier is under review; the review queue will reset at 2026-12-26 11:03:51 UTC+8", "", 429, 0, false},
		{"rpm with reset rejected", "Rate limit exceeded (RPM), usage will reset at 2026-12-26 11:03:51 UTC+8", "", 429, 0, false},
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
			if e.RetryAfter != tc.want || !e.RetryAfterAt.Equal(wantAt) || e.UsageWindowLimited() != tc.longWindow || e.ExplicitReset != (tc.want > 0) {
				t.Fatalf("retry after %v at %v, long window %v, explicit %v (body %q)", e.RetryAfter, e.RetryAfterAt, e.UsageWindowLimited(), e.ExplicitReset, e.Body)
			}
		})
	}
}

func TestStreamErrorPrecedenceAndRetryableTokens(t *testing.T) {
	t.Run("precedence request-specific over exhaustion over permission", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			typ, code    string
			raw          string
			wantStatus   int
			wantQuota    bool
			wantFailover bool
		}{
			{
				name:         "permission_error with insufficient user balance becomes quota",
				typ:          "permission_error",
				code:         "billing_error",
				raw:          `{"type":"error","error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`,
				wantStatus:   http.StatusForbidden,
				wantQuota:    true,
				wantFailover: true,
			},
			{
				name:         "anthropic style permission_error credit balance too low",
				typ:          "permission_error",
				raw:          `{"type":"error","error":{"type":"permission_error","message":"Your credit balance is too low"}}`,
				wantStatus:   http.StatusForbidden,
				wantQuota:    true,
				wantFailover: true,
			},
			{
				name:         "bare permission_error stays non-quota non-failover",
				typ:          "permission_error",
				raw:          `{"type":"error","error":{"type":"permission_error","message":"Not authorized for model"}}`,
				wantStatus:   0,
				wantQuota:    false,
				wantFailover: false,
			},
			{
				name:         "bare billing_error under permission_error stays non-quota",
				typ:          "permission_error",
				code:         "billing_error",
				raw:          `{"type":"error","error":{"type":"permission_error","code":"billing_error","message":"Verify payment card"}}`,
				wantStatus:   0,
				wantQuota:    false,
				wantFailover: false,
			},
			{
				name:         "content_policy_violation overrides exhaustion phrase",
				typ:          "permission_error",
				code:         "content_policy_violation",
				raw:          `{"type":"error","error":{"type":"permission_error","code":"content_policy_violation","message":"Blocked prompt with insufficient user balance"}}`,
				wantStatus:   0,
				wantQuota:    false,
				wantFailover: false,
			},
			{
				name:         "context_length_exceeded overrides exhaustion phrase",
				typ:          "invalid_request_error",
				code:         "context_length_exceeded",
				raw:          `{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Context too long; insufficient balance"}}`,
				wantStatus:   0,
				wantQuota:    false,
				wantFailover: false,
			},
			{
				name:         "invalid_request_error without quota code ignores exhaustion phrase",
				typ:          "invalid_request_error",
				raw:          `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid param mentioning insufficient balance"}}`,
				wantStatus:   0,
				wantQuota:    false,
				wantFailover: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := newStreamError("stream error", tc.typ, tc.code, SanitizeErrorBody(tc.raw), "", tc.raw)
				var status *HTTPError
				gotStatus := 0
				gotQuota := false
				if errors.As(err, &status) {
					gotStatus = status.StatusCode
					gotQuota = status.IsQuotaExhausted()
				}
				if gotStatus != tc.wantStatus || gotQuota != tc.wantQuota || IsFailoverEligibleError(err) != tc.wantFailover {
					t.Fatalf("status=%d (want %d), quota=%v (want %v), failover=%v (want %v)",
						gotStatus, tc.wantStatus, gotQuota, tc.wantQuota, IsFailoverEligibleError(err), tc.wantFailover)
				}
			})
		}
	})

	t.Run("retryable tokens and long reset suppression", func(t *testing.T) {
		for _, token := range []string{"529", "internal_server_error", "upstream_error", "timeout_error"} {
			e := &StreamError{Code: token, Summary: token}
			if !e.Retryable() || !IsTransientError(e) || !IsFailoverEligibleError(e) {
				t.Fatalf("token %q: retryable=%v transient=%v failover=%v", token, e.Retryable(), IsTransientError(e), IsFailoverEligibleError(e))
			}
		}
		for _, token := range []string{"credits_exhausted", "insufficient_balance"} {
			e := &StreamError{Code: token, Summary: token}
			if e.Retryable() || IsTransientError(e) {
				t.Fatalf("quota token %q must not be retryable", token)
			}
		}

		future := time.Now().UTC().Add(4 * time.Hour)
		longResetRaw := `{"error":{"type":"rate_limit_error","message":"usage exceeds frequency limit, will reset at ` + future.Format(time.DateTime) + ` UTC"}}`
		longErr := chatStreamError(longResetRaw, "")
		if longErr.Retryable() {
			t.Fatal("StreamError.Retryable() must return false for multi-hour scheduled reset")
		}
		var status *HTTPError
		if !errors.As(longErr, &status) || !status.ExplicitReset || !status.Retryable() || !IsFailoverEligibleError(longErr) {
			t.Fatalf("wrapped status should keep ExplicitReset and failover eligibility: status=%+v", status)
		}

		windowRaw := `{"error":{"type":"rate_limit_error","message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}}`
		windowErr := chatStreamError(windowRaw, "")
		if windowErr.Retryable() {
			t.Fatal("StreamError.Retryable() must return false for usage-window limit")
		}
		if !errors.As(windowErr, &status) || !status.UsageWindowLimited() || !IsFailoverEligibleError(windowErr) {
			t.Fatalf("wrapped status lost UsageWindowLimited: status=%+v", status)
		}
	})
}
