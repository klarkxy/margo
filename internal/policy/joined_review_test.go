package policy

import (
	"errors"
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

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
