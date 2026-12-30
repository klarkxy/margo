package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPErrorQuotaExhaustedClassification(t *testing.T) {
	cases := []struct {
		name      string
		err       *HTTPError
		wantQuota bool
		wantRetry bool
	}{
		{
			name:      "nil error",
			err:       nil,
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "429 json insufficient_quota code",
			err:       &HTTPError{StatusCode: 429, Body: `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota."}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 json billing_hard_limit_reached",
			err:       &HTTPError{StatusCode: 429, Body: `{"error":{"code":"billing_hard_limit_reached","message":"Billing hard limit has been reached"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 json credits_exhausted type",
			err:       &HTTPError{StatusCode: 429, Body: `{"error":{"type":"credits_exhausted","message":"no remaining balance"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 nested response.error.code",
			err:       &HTTPError{StatusCode: 429, Body: `{"response":{"error":{"code":"insufficient_quota","message":"quota exceeded"}}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 sanitized summary insufficient_quota",
			err:       &HTTPError{StatusCode: 429, Body: "insufficient_quota: You exceeded your current quota, please check your plan"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 phrase credits exhausted",
			err:       &HTTPError{StatusCode: 429, Body: "Credits Exhausted for this account"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 phrase insufficient balance",
			err:       &HTTPError{StatusCode: 429, Body: "Account has Insufficient Balance"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 phrase out of credits",
			err:       &HTTPError{StatusCode: 429, Body: "organization is out of credits"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 phrase billing hard limit",
			err:       &HTTPError{StatusCode: 429, Body: "reached your billing hard limit"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "429 transient rate_limit_exceeded",
			err:       &HTTPError{StatusCode: 429, Body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Rate limit reached for RPM/TPM"}}`},
			wantQuota: false,
			wantRetry: true,
		},
		{
			name:      "429 transient too many requests",
			err:       &HTTPError{StatusCode: 429, Body: "Too Many Requests: please retry after 10s"},
			wantQuota: false,
			wantRetry: true,
		},
		{
			name:      "429 transient gemini per-minute quota stays retryable",
			err:       &HTTPError{StatusCode: 429, Body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You exceeded your current quota, please check your plan and billing details. Quota exceeded for metric: generate_content_free_tier_requests_per_minute. Please retry in 12s."}}`},
			wantQuota: false,
			wantRetry: true,
		},
		{
			name:      "429 empty body",
			err:       &HTTPError{StatusCode: 429, Body: ""},
			wantQuota: false,
			wantRetry: true,
		},
		{
			name:      "503 with quota phrase is not 429 quota",
			err:       &HTTPError{StatusCode: 503, Body: "insufficient_quota"},
			wantQuota: false,
			wantRetry: true,
		},
		{
			name:      "400 with quota phrase is not 429 quota",
			err:       &HTTPError{StatusCode: 400, Body: "insufficient_quota"},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 explicit insufficient user balance is quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "403 explicit credits_exhausted code is quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"code":"credits_exhausted","message":"no remaining credits"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "403 explicit credit balance too low is quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","message":"Your credit balance is too low to access the API"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "403 plain text insufficient user balance is quota",
			err:       &HTTPError{StatusCode: 403, Body: "Insufficient user balance"},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "403 bare forbidden is not quota",
			err:       &HTTPError{StatusCode: 403, Body: "Forbidden"},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 empty body is not quota",
			err:       &HTTPError{StatusCode: 403, Body: ""},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 generic permission_error is not quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","message":"Access denied to this model"}}`},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 bare billing_error without exhaustion evidence is not quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"billing_error","code":"billing_error","message":"Please verify your payment method"}}`},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 content_policy_violation mentioning balance is not quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","code":"content_policy_violation","message":"Blocked prompt mentioning insufficient user balance"}}`},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 echoed outer field with balance phrase does not override structured error",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"permission_error","message":"Access denied"},"request":{"prompt":"insufficient user balance"}}`},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 json without error object ignores echoed request prompt",
			err:       &HTTPError{StatusCode: 403, Body: `{"request":{"prompt":"insufficient user balance"},"trace":"abc"}`},
			wantQuota: false,
			wantRetry: false,
		},
		{
			name:      "403 structured reason field with credit balance too low is quota",
			err:       &HTTPError{StatusCode: 403, Body: `{"error":{"type":"billing_error","reason":"Your credit balance is too low to access the API"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "403 outer bad_request does not mask nested insufficient_quota code",
			err:       &HTTPError{StatusCode: 403, Body: `{"type":"bad_request","error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`},
			wantQuota: true,
			wantRetry: false,
		},
		{
			name:      "402 paid feature is not quota",
			err:       &HTTPError{StatusCode: 402, Body: `{"error":{"type":"billing_error","message":"Requires a premium feature"}}`},
			wantQuota: false,
			wantRetry: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.IsQuotaExhausted(); got != tc.wantQuota {
				t.Errorf("IsQuotaExhausted() = %v, want %v", got, tc.wantQuota)
			}
			if got := tc.err.Retryable(); got != tc.wantRetry {
				t.Errorf("Retryable() = %v, want %v", got, tc.wantRetry)
			}
		})
	}
}

func TestClientPostPreservesQuotaFlagAcrossBodySanitization(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
		wantQuota  bool
		wantRetry  bool
	}{
		{
			name:       "plain text quota error redacted to empty body still flagged",
			statusCode: http.StatusTooManyRequests,
			body:       "You exceeded your current quota for key sk-secret1234567890",
			wantQuota:  true,
			wantRetry:  false,
		},
		{
			name:       "403 plain text balance exhaustion with secret stays flagged",
			statusCode: http.StatusForbidden,
			body:       "Insufficient user balance for key sk-secret1234567890",
			wantQuota:  true,
			wantRetry:  false,
		},
		{
			name:       "403 bare permission error stays non-quota",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"type":"permission_error","message":"Access denied for sk-secret1234567890"}}`,
			wantQuota:  false,
			wantRetry:  false,
		},
		{
			name:       "json quota error",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`,
			wantQuota:  true,
			wantRetry:  false,
		},
		{
			name:       "plain text rate limit stays retryable",
			statusCode: http.StatusTooManyRequests,
			body:       "Too Many Requests: RPM exceeded",
			wantQuota:  false,
			wantRetry:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			c := &Client{
				Provider:   Provider{Name: "p", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL, APIKey: "sk-secret1234567890"},
				HTTPClient: srv.Client(),
			}
			var gotErr error
			for _, err := range c.Stream(t.Context(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
				if err != nil {
					gotErr = err
				}
			}
			var httpErr *HTTPError
			if !errors.As(gotErr, &httpErr) {
				t.Fatalf("expected *HTTPError, got %v", gotErr)
			}
			if httpErr.IsQuotaExhausted() != tc.wantQuota {
				t.Errorf("IsQuotaExhausted() = %v, want %v", httpErr.IsQuotaExhausted(), tc.wantQuota)
			}
			if httpErr.Retryable() != tc.wantRetry {
				t.Errorf("Retryable() = %v, want %v", httpErr.Retryable(), tc.wantRetry)
			}
			if !IsFailoverEligibleError(httpErr) {
				t.Error("expected HTTPError to remain failover-eligible")
			}
			if strings.Contains(httpErr.Error(), "sk-secret1234567890") {
				t.Fatalf("API key leaked in error: %s", httpErr.Error())
			}
		})
	}
}
