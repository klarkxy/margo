package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBudgetTimeoutFailureReportsTimeout(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	result, err := Run(context.Background(), Options{Input: timeoutTestInput(t), Client: &blockAllStreamer{}, Model: "fake", Plan: "groups", Timeout: 200 * time.Millisecond, Artifacts: artifacts})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if len(result.Failures) == 0 {
		t.Fatalf("expected failures, got %#v", result.Failures)
	}
	const want = "timed out after 200ms of active review time"
	for _, failure := range result.Failures {
		if failure.Error != want {
			t.Fatalf("failure %s error = %q, want %q", failure.Agent, failure.Error, want)
		}
	}
	data, rerr := os.ReadFile(filepath.Join(result.LogDir, "failures.json"))
	if rerr != nil {
		t.Fatalf("expected failures.json: %v", rerr)
	}
	if !strings.Contains(string(data), want) || strings.Contains(string(data), "context canceled") {
		t.Fatalf("failures.json does not name the timeout: %s", data)
	}
}

func TestParentCancelFailureKeepsCanceled(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	result, err := Run(ctx, Options{Input: timeoutTestInput(t), Client: &blockAllStreamer{}, Model: "fake", Plan: "groups", Timeout: time.Minute, Artifacts: artifacts})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if len(result.Failures) == 0 {
		t.Fatalf("expected failures, got %#v", result.Failures)
	}
	for _, failure := range result.Failures {
		if !strings.Contains(failure.Error, "context canceled") || strings.Contains(failure.Error, "timed out") {
			t.Fatalf("failure %s error = %q, want a plain cancellation", failure.Agent, failure.Error)
		}
	}
}

func TestFailureTextNamesOnlyBudgetCancellations(t *testing.T) {
	budgetCtx, cancelBudget := context.WithCancelCause(context.Background())
	cancelBudget(ErrReviewTimeout)
	derived, cancelDerived := context.WithCancel(budgetCtx)
	defer cancelDerived()
	parentCtx, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	canceled := fmt.Errorf("reviewer group 2: %w", context.Canceled)
	cases := []struct {
		name    string
		ctx     context.Context
		err     error
		timeout time.Duration
		want    string
	}{
		{"budget", budgetCtx, canceled, 90 * time.Second, "timed out after 1m30s of active review time"},
		{"derived from budget", derived, canceled, 90 * time.Second, "timed out after 1m30s of active review time"},
		{"parent cancel", parentCtx, canceled, 90 * time.Second, "reviewer group 2: context canceled"},
		{"other error under budget", budgetCtx, errors.New("api down"), 90 * time.Second, "api down"},
		{"deadline exceeded", budgetCtx, context.DeadlineExceeded, 90 * time.Second, context.DeadlineExceeded.Error()},
		{"no error", budgetCtx, nil, 90 * time.Second, ""},
	}
	for _, tc := range cases {
		if got := failureText(tc.ctx, tc.err, tc.timeout); got != tc.want {
			t.Fatalf("%s: failureText = %q, want %q", tc.name, got, tc.want)
		}
	}
}
