package policy

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

func TestJoinedRejectionCountsOneTransientFailurePerAttempt(t *testing.T) {
	b := NewBreakerSet()
	for i := range 3 {
		at := testNow.Add(time.Duration(i) * time.Minute)
		cause := errors.Join(&llm.HTTPError{StatusCode: 400}, &llm.HTTPError{StatusCode: 503}, &llm.HTTPError{StatusCode: 502})
		class := ClassifyError(cause)
		if class != ErrClassProviderRejected {
			t.Fatalf("job class = %s", class)
		}
		b.RecordError("mixed", cause, class, at)
		if b.IsHealthy("mixed", at) != (i < 2) {
			t.Fatalf("incorrect breaker state after %d attempts", i+1)
		}
	}
}

func TestJoinedReviewFailurePriority(t *testing.T) {
	auth := &llm.HTTPError{StatusCode: 401}
	quota := &llm.HTTPError{StatusCode: 402, Body: "credits exhausted"}
	transient := &llm.HTTPError{StatusCode: 503}
	for _, tc := range []struct {
		a, b error
		want ErrorClass
	}{
		{auth, review.ErrReviewTimeout, ErrClassProviderRejected},
		{auth, transient, ErrClassProviderRejected},
		{&llm.RequestError{Err: errors.New("redirect blocked")}, transient, ErrClassProviderRejected},
		{&llm.MagpieIdentityError{Err: errors.New("gateway mismatch")}, transient, ErrClassProviderRejected},
		{&llm.StreamProtocolError{Err: errors.New("bad event")}, review.ErrReviewTimeout, ErrClassProviderTransient},
		{&llm.StreamError{Type: "invalid_request_error"}, &llm.StreamError{Type: "server_error"}, ErrClassProviderRejected},
		{quota, auth, ErrClassProviderQuota},
		{&llm.StreamBreakerError{Drops: 3}, transient, ErrClassProviderStreamBreaker},
		{transient, review.ErrReviewTimeout, ErrClassProviderTransient},
		{review.ErrReviewTimeout, errors.New("turn limit"), ErrClassIncompleteRetry},
	} {
		for _, causes := range []error{errors.Join(tc.a, tc.b), errors.Join(tc.b, tc.a)} {
			err := fmt.Errorf("review: %w", &review.IncompleteRetryableError{Cause: fmt.Errorf("workers: %w", causes)})
			if got := ClassifyError(err); got != tc.want {
				t.Errorf("%v classified %s, want %s", err, got, tc.want)
			}
		}
	}
}

func TestIncompleteReviewAllowanceAndBreakerAccounting(t *testing.T) {
	const endpoint = "up/limited"
	for _, tc := range []struct {
		name  string
		reset time.Duration
		trips bool
		other []error
	}{
		{"dated", 3 * time.Minute, false, nil},
		{"expired", time.Minute, false, nil},
		{"expired with permanent refusal", time.Minute, false, []error{&llm.RequestError{Err: errors.New("certificate rejected")}}},
		{"expired with independent transient failures", time.Minute, true, []error{&llm.HTTPError{StatusCode: 503}, &llm.StreamProtocolError{Err: errors.New("bad event")}}},
		{"future with independent transient failures", 3 * time.Minute, true, []error{&llm.HTTPError{StatusCode: 503}}},
		{"longer allowance wins", 2 * time.Hour, true, []error{&llm.HTTPError{StatusCode: 503}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBreakerSet()
			for i := range 3 {
				received := testNow.Add(time.Duration(i) * time.Minute)
				at := received.Add(2 * time.Minute)
				quota := &llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached", RetryAfter: tc.reset, RetryAfterAt: received.Add(tc.reset)}
				// The same limit can arrive in both the worker report and the
				// joined failure. Neither the job nor the breaker may replay it.
				causes := append([]error{quota}, tc.other...)
				if i == 1 {
					slices.Reverse(causes)
				}
				err := &review.IncompleteRetryableError{Cause: errors.Join(
					review.ErrReviewTimeout,
					&review.EndpointError{Endpoint: endpoint, Err: errors.Join(causes...)},
				)}
				if class := ClassifyError(err); class != ErrClassProviderQuota || Transient(class) {
					t.Fatalf("attempt %d: unexpected retry policy %s", i+1, class)
				}
				for name, cause := range review.EndpointFailuresWithLimits(err, "up/home", map[string]error{endpoint: quota}) {
					b.RecordError(name, cause, ClassifyError(cause), at)
				}
				var want time.Time
				if tc.reset > 2*time.Minute {
					want = received.Add(tc.reset)
				}
				if i == 2 && tc.trips && at.Add(NewBreaker().Cooldown).After(want) {
					want = at.Add(NewBreaker().Cooldown)
				}
				if got := b.OpenUntil(endpoint, at); !got.Equal(want) || !b.IsHealthy("up/home", at) {
					t.Fatalf("attempt %d: endpoint cooldown = %v, want %v; home = %v", i+1, got, want, b.OpenUntil("up/home", at))
				}
			}
		})
	}
}
