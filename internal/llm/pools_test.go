package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestPoolValidateAndCandidateOrdering(t *testing.T) {
	ResetPoolCursorsForTest()
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: ProtocolOpenAIChat, BaseURL: "https://p1.example/v1"},
		{Name: "p2", Protocol: ProtocolOpenAIChat, BaseURL: "https://p2.example/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"fail": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/m1", "p2/m2"},
		},
		"rr": {
			Strategy: store.PoolStrategyRoundRobin,
			Models:   []string{"p1/m1", "p2/m2"},
		},
		"bad": {
			Models: []string{"unknown/m1"},
		},
	}

	if err := ValidateModelSelection(cfg, "@fail"); err != nil {
		t.Fatalf("ValidateModelSelection(@fail): %v", err)
	}
	if err := ValidateModelSelection(cfg, "@missing"); err == nil {
		t.Fatal("expected unknown pool error")
	}
	if err := ValidateModelSelection(cfg, "@bad"); err == nil {
		t.Fatal("expected unknown provider inside pool error")
	}

	// Failover keeps primary first when healthy, and deprioritizes unhealthy primary
	got, _, _, err := NextPoolCandidates(cfg, "@fail", func(m string) bool { return true })
	if err != nil || !reflect.DeepEqual(got, []string{"p1/m1", "p2/m2"}) {
		t.Fatalf("healthy failover = %v, %v", got, err)
	}
	got, _, _, err = NextPoolCandidates(cfg, "@fail", func(m string) bool { return m != "p1/m1" })
	if err != nil || !reflect.DeepEqual(got, []string{"p2/m2", "p1/m1"}) {
		t.Fatalf("degraded-primary failover = %v, %v", got, err)
	}

	// Round-robin rotates starting slot across consecutive attempts
	rr1, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	rr2, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	rr3, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	if !reflect.DeepEqual(rr1, []string{"p1/m1", "p2/m2"}) ||
		!reflect.DeepEqual(rr2, []string{"p2/m2", "p1/m1"}) ||
		!reflect.DeepEqual(rr3, []string{"p1/m1", "p2/m2"}) {
		t.Fatalf("round-robin sequence = %v, %v, %v", rr1, rr2, rr3)
	}

	// Error classification
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 408, Body: "request timeout"}) {
		t.Fatal("408 should be failover-eligible")
	}
	if !IsFailoverEligibleError(&StreamError{Code: "408", Summary: "request timeout"}) {
		t.Fatal("stream 408 error should be failover-eligible")
	}
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 503, Body: "unavailable"}) {
		t.Fatal("503 should be failover-eligible")
	}
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 429, Body: "rate limit"}) {
		t.Fatal("429 should be failover-eligible")
	}
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 429, Body: `{"error":{"code":"insufficient_quota"}}`}) {
		t.Fatal("429 insufficient_quota should be failover-eligible")
	}
	if !IsFailoverEligibleError(&TransportError{Err: errors.New("connection refused")}) {
		t.Fatal("transport error should be failover-eligible")
	}
	if !IsFailoverEligibleError(&StreamError{Prefix: "openai responses stream error", Type: "server_error", Summary: "upstream stream failed"}) {
		t.Fatal("stream error should be failover-eligible")
	}
	if !IsFailoverEligibleError(&StreamBreakerError{Drops: 3, Cause: &StreamClosedError{Truncated: true}}) {
		t.Fatal("stream breaker error should be failover-eligible")
	}
	if !IsFailoverEligibleError(&TurnTimeoutError{Timeout: 10 * time.Minute}) {
		t.Fatal("turn timeout error should be failover-eligible")
	}
	if IsFailoverEligibleError(context.Canceled) || IsFailoverEligibleError(context.DeadlineExceeded) {
		t.Fatal("context cancellation/deadline must not fail over")
	}
}

func TestIsTransientError(t *testing.T) {
	for _, err := range []error{
		&HTTPError{StatusCode: 408, Body: "request timeout"},
		&HTTPError{StatusCode: 429, Body: "rate limit"},
		&HTTPError{StatusCode: 500, Body: "internal"},
		&HTTPError{StatusCode: 503, Body: "overloaded"},
		&TransportError{Err: errors.New("reset")},
		&StreamClosedError{},
		&StreamIdleError{Idle: time.Second},
		&TurnTimeoutError{Timeout: 10 * time.Minute},
		&StreamError{Code: "408", Summary: "request timeout"},
		&StreamError{Type: "408", Summary: "request timeout"},
		&StreamError{Code: "rate_limit_exceeded", Summary: "rate limit"},
	} {
		if !IsTransientError(err) {
			t.Fatalf("expected transient error for %T (%v)", err, err)
		}
	}
	for _, err := range []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		&HTTPError{StatusCode: 400, Body: "bad request"},
		&HTTPError{StatusCode: 401, Body: "unauthorized"},
		&HTTPError{StatusCode: 402, Body: "quota"},
		&HTTPError{StatusCode: 403, Body: "forbidden"},
		&HTTPError{StatusCode: 404, Body: "not found"},
		&HTTPError{StatusCode: 422, Body: "unprocessable"},
		&StreamError{Code: "404", Summary: "not found"},
		&StreamError{Type: "not_found_error", Summary: "not found"},
		&StreamError{Code: "invalid_request_error", Summary: "bad request"},
		&StreamBreakerError{Drops: 3, Cause: &StreamClosedError{Truncated: true}},
		&StreamBreakerError{Drops: 3, Cause: &StreamIdleError{Idle: time.Second}},
		errors.New("other"),
	} {
		if IsTransientError(err) {
			t.Fatalf("expected non-transient error for %T (%v)", err, err)
		}
	}
}

func TestParseRetryAfterAndHTTPPost(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{name: "seconds", header: http.Header{"Retry-After": {"12"}}, want: 12 * time.Second},
		{name: "zero seconds", header: http.Header{"Retry-After": {"0"}}, want: 0},
		{name: "overflow seconds", header: http.Header{"Retry-After": {"99999999999999999999"}}, want: 0},
		{name: "http date future", header: http.Header{"Retry-After": {now.Add(25 * time.Second).Format(http.TimeFormat)}}, want: 25 * time.Second},
		{name: "http date past", header: http.Header{"Retry-After": {now.Add(-10 * time.Second).Format(http.TimeFormat)}}, want: 0},
		{name: "invalid header", header: http.Header{"Retry-After": {"not-a-date"}}, want: 0},
		{name: "retry-after-ms", header: http.Header{"Retry-After-Ms": {"2500"}}, want: 2500 * time.Millisecond},
		{name: "retry-after takes precedence over ms", header: http.Header{"Retry-After": {"7"}, "Retry-After-Ms": {"2500"}}, want: 7 * time.Second},
		{name: "zero retry-after falls back to ms", header: http.Header{"Retry-After": {"0"}, "Retry-After-Ms": {"300"}}, want: 300 * time.Millisecond},
		{name: "invalid retry-after falls back to ms", header: http.Header{"Retry-After": {"soon"}, "Retry-After-Ms": {"300"}}, want: 300 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.header, now); got != tc.want {
			t.Fatalf("%s: parseRetryAfter = %v, want %v", tc.name, got, tc.want)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test-Case") {
		case "429":
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
		default:
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
		}
	}))
	defer srv.Close()

	client := &Client{
		Provider:   Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL + "/v1"},
		HTTPClient: srv.Client(),
	}
	req429 := func(code string) error {
		rt := srv.Client().Transport
		client.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("X-Test-Case", code)
			return rt.RoundTrip(r)
		})}
		for _, err := range client.Stream(context.Background(), Request{Model: "m1"}) {
			if err != nil {
				return err
			}
		}
		return nil
	}

	var httpErr *HTTPError
	if err := req429("429"); !errors.As(err, &httpErr) || httpErr.StatusCode != 429 || httpErr.RetryAfter != 9*time.Second {
		t.Fatalf("429 err = %v (httpErr=%+v), want RetryAfter=9s", err, httpErr)
	}
	httpErr = nil
	if err := req429("400"); !errors.As(err, &httpErr) || httpErr.StatusCode != 400 || httpErr.RetryAfter != 0 {
		t.Fatalf("400 err = %v (httpErr=%+v), want RetryAfter=0", err, httpErr)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestJoinedStreamFailover(t *testing.T) {
	rejected := &StreamError{Type: "invalid_request_error"}
	retryable := &StreamError{Type: "server_error"}
	for _, tc := range []struct {
		other error
		want  bool
	}{
		{retryable, true},
		{&StreamError{Type: "context_length_exceeded"}, false},
		{&HTTPError{StatusCode: 401}, true},
		{errors.Join(retryable, context.Canceled), false},
		{errors.Join(retryable, context.DeadlineExceeded), false},
	} {
		for _, cause := range []error{errors.Join(rejected, tc.other), errors.Join(tc.other, rejected)} {
			err := fmt.Errorf("incomplete: %w", errors.Join(errors.New("format"), fmt.Errorf("reviewers: %w", cause)))
			if got := IsFailoverEligibleError(err); got != tc.want {
				t.Errorf("failover(%v)=%v, want %v", err, got, tc.want)
			}
		}
	}
}

func TestTurnTimeoutErrorSemantics(t *testing.T) {
	err := &TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute, Retries: 2}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("TurnTimeoutError must not unwrap to context errors: %v", err)
	}
	if !IsTransientError(err) || !IsFailoverEligibleError(err) {
		t.Fatalf("TurnTimeoutError must be transient and failover-eligible")
	}
	wrapped := fmt.Errorf("direction 1: %w", err)
	if !IsTransientError(wrapped) || !IsFailoverEligibleError(wrapped) || errors.Is(wrapped, context.DeadlineExceeded) {
		t.Fatalf("wrapped TurnTimeoutError lost classification: %v", wrapped)
	}
	if err.Error() != "model turn timed out after 10m0s" {
		t.Fatalf("Error() = %q", err.Error())
	}
	if (&TurnTimeoutError{}).Error() != "model turn timed out" || (*TurnTimeoutError)(nil).Error() != "model turn timed out" {
		t.Fatalf("zero/nil Error() mismatch")
	}
}
