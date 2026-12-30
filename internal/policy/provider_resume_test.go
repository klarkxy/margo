package policy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
)

func TestNewStreamFailuresResumeOnlyAfterCooldown(t *testing.T) {
	for _, trigger := range []Trigger{TriggerWatch, TriggerManual, TriggerBatchRetry} {
		t.Run(string(trigger), func(t *testing.T) {
			in := baseInput()
			failure := &llm.StreamBreakerError{Drops: 3, Cause: &llm.StreamClosedError{Truncated: true}}
			last := AttemptSummary{Trigger: trigger, ID: "broken", Head: in.Pull.HeadSHA, Outcome: state.OutcomeFailed, ErrorClass: ClassifyError(failure), FinishedAt: in.Now}
			if trigger != TriggerWatch {
				in.Request = &state.Request{Via: string(trigger), ID: "same", Head: last.Head, Params: state.ReviewParams{Fresh: true}, BatchAccount: in.Me, BatchAttemptID: "original"}
				last.RequestID = in.Request.ID
			}
			in.LastFinishedID = last.ID
			in.Attempts = []AttemptSummary{last}
			if decision := Decide(in); decision.Action == ActionRun || decision.Retry > 0 {
				t.Fatal("revived old record", decision)
			}
			for retry := 0; retry < MaxRetries; retry++ {
				last.Retry = retry
				last.RetryNotBefore = ProviderRetryTime(last.ErrorClass, failure, retry, in.Now)
				expected := in.Now.Add(time.Duration(1+retry) * 5 * time.Minute)
				in.Attempts[0] = last
				wait := Decide(in)
				if wait.Action != ActionWait || wait.Reason != ReasonRetryBackoff || wait.Retry != retry+1 || !wait.At.Equal(expected) || wait.ClearRequest {
					t.Fatal(wait)
				}
				ready := in
				ready.Now = expected
				if decision := Decide(ready); decision.Action != ActionRun || decision.Trigger != trigger || decision.Retry != retry+1 || decision.Params.Fresh {
					t.Fatal(decision)
				}
			}
			in.Attempts[0].Retry = MaxRetries
			if decision := Decide(in); decision.Action == ActionRun || decision.Retry > 0 {
				t.Fatal("overran retry count", decision)
			}
			in.Attempts[0].Retry = 0
			in.Settings.MaxRetriesSet, in.Settings.MaxRetries = true, 0
			if decision := Decide(in); decision.Action == ActionRun || decision.Retry > 0 {
				t.Fatal("ignored disabled retries", decision)
			}
		})
	}
}

func TestProviderRetryTimeAndTransportDeadline(t *testing.T) {
	for _, err := range []error{&llm.TransportError{Err: context.DeadlineExceeded}, &llm.StreamClosedError{Err: context.DeadlineExceeded}} {
		if class := ClassifyError(err); class != ErrClassProviderTransient {
			t.Fatal(class)
		}
	}
	if ClassifyError(context.DeadlineExceeded) != ErrClassTimeout || ClassifyError(&llm.TransportError{Err: context.Canceled}) != ErrClassCanceled {
		t.Fatal("client cancellation became transient")
	}
	for _, code := range []int{429, 503} {
		reset := testNow.Add(3 * time.Minute)
		failure := &llm.HTTPError{StatusCode: code, RetryAfter: 5 * time.Minute, RetryAfterAt: reset}
		if due := ProviderRetryTime(ClassifyError(failure), failure, 0, testNow); !due.Equal(reset) {
			t.Fatal(code, due)
		}
		if due := ProviderRetryTime(ClassifyError(failure), failure, 0, reset.Add(time.Second)); !due.IsZero() {
			t.Fatal("extended expired upstream limit", due)
		}
	}
	rejected := errors.Join(&llm.HTTPError{StatusCode: 400}, &llm.StreamBreakerError{Drops: 3})
	if due := ProviderRetryTime(ClassifyError(rejected), rejected, 0, testNow); !due.IsZero() {
		t.Fatal("terminal rejection scheduled", due)
	}
}
