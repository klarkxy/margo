package policy

import (
	"errors"
	"fmt"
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
