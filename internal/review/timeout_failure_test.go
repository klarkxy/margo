package review

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

const timeoutText = "timed out after %s of active review time"

func wantTimeoutText(d time.Duration) string { return fmt.Sprintf(timeoutText, d) }

func assertTimeoutFailure(t *testing.T, label, got string, d time.Duration) {
	t.Helper()
	if got != wantTimeoutText(d) {
		t.Fatalf("%s error = %q, want %q", label, got, wantTimeoutText(d))
	}
}

func failureByAgent(t *testing.T, result Result, agent string) Failure {
	t.Helper()
	for _, failure := range result.Failures {
		if failure.Agent == agent {
			return failure
		}
	}
	t.Fatalf("no failure for %s: %#v", agent, result.Failures)
	return Failure{}
}

func agentReportByName(t *testing.T, result Result, name string) AgentReport {
	t.Helper()
	for _, report := range result.Agents {
		if report.Name == name {
			return report
		}
	}
	t.Fatalf("no agent report for %s: %#v", name, result.Agents)
	return AgentReport{}
}

type blockBothDirectionsStreamer struct{}

func (s *blockBothDirectionsStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	switch {
	case strings.Contains(text, "plan the review"):
		out := `{"directions":[{"name":"d1","focus":"f1","questions":["q1?"]},{"name":"d2","focus":"f2","questions":["q2?"]}]}`
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", out) {
				if !yield(ev, nil) {
					return
				}
			}
		}
	case strings.Contains(text, "review direction"):
		return func(yield func(llm.Event, error) bool) {
			if !yield(llm.Event{Kind: llm.EventTextDelta, Text: ""}, nil) {
				return
			}
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
		}
	default:
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", "1. Purpose\nCheck.") {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestBudgetTimeoutNamesTimeoutWhileWaitingForSlot(t *testing.T) {
	const timeout = 200 * time.Millisecond
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	result, err := Run(context.Background(), Options{Input: testInput(), Client: &blockBothDirectionsStreamer{}, Model: "fake", Plan: "survey", Timeout: timeout, Pool: NewWorkerPool(1), Artifacts: artifacts})
	if err == nil || !errors.Is(err, ErrReviewTimeout) {
		t.Fatalf("expected a review timeout error, got %v", err)
	}
	if len(result.Failures) != 2 {
		t.Fatalf("expected active and slot-waiting direction reviewers to fail, got %#v", result.Failures)
	}
	for _, failure := range result.Failures {
		assertTimeoutFailure(t, failure.Agent, failure.Error, timeout)
	}
}

func TestBudgetTimeoutWithOnlyTruncatedAndBlockedDirections(t *testing.T) {
	client := &scriptedStreamer{fn: func(ctx context.Context, req llm.Request) ([]llm.Event, error) {
		task := lastText(req)
		switch {
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", directionsJSON(2)), nil
		case strings.Contains(task, "review direction 1"):
			read := toolCallEvents("read", "read_file", `{"path":"a.go"}`)
			return append(read[:len(read)-1], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950}}, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"}), nil
		case strings.Contains(task, "review direction 2"):
			<-ctx.Done()
			return nil, ctx.Err()
		case req.ToolChoice == llm.ToolChoiceNone:
			return terminalEvents("", `{"findings":[]}`), nil
		default:
			return terminalEvents("", "Survey facts."), nil
		}
	}}
	res, err := Run(t.Context(), Options{Input: truncationTestInput(t), Client: client, Model: "fake", ContextWindow: 1000, Timeout: 500 * time.Millisecond})
	if !errors.Is(err, ErrReviewTimeout) || !res.TimedOut || res.Coverage == nil || res.Coverage.RunFailure == nil ||
		res.Coverage.RunFailure.Classification != store.FailureTimeout || res.Coverage.ReviewedDirections() != 0 || res.Coverage.FailedDirections != 2 ||
		len(res.IncompleteDirections) != 2 || !isTruncatedStop(agentReportByName(t, res, "reviewer-d1").Stats) || agentReportByName(t, res, "reviewer-d1").Failed {
		t.Fatalf("timeout after a valid but truncated reply: err=%v agents=%+v coverage=%+v", err, res.Agents, res.Coverage)
	}
}

type mixedTimeoutStreamer struct{ blockBothDirectionsStreamer }

func (s *mixedTimeoutStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	// Direction 1 starts first (leader), opens launchGate, and blocks until the
	// review budget expires; direction 2 then hits a concurrent 401 rejection.
	if strings.Contains(lastText(req), "review direction 2") {
		return func(yield func(llm.Event, error) bool) {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 401})
		}
	}
	return s.blockBothDirectionsStreamer.Stream(ctx, req)
}

func TestFinalBudgetTimeoutKeepsRunFailureAlongsideProviderRejection(t *testing.T) {
	result, err := Run(t.Context(), Options{
		Input: surveyTestInput(t), Client: &mixedTimeoutStreamer{}, Model: "fake",
		Plan: "survey", Timeout: 400 * time.Millisecond,
	})
	if !result.TimedOut || !errors.Is(err, ErrReviewTimeout) || result.Coverage == nil || result.Coverage.RunFailure == nil ||
		result.Coverage.RunFailure.Classification != store.FailureTimeout || len(result.EndpointLimits()) == 0 {
		t.Fatalf("lost timeout or provider failure: coverage=%+v limits=%v err=%v", result.Coverage, result.EndpointLimits(), err)
	}
}

func TestRetryableBudgetTimeoutKeepsRunFailureAndEndpointLimit(t *testing.T) {
	for _, mode := range []string{"retry", "failover", "both"} {
		t.Run(mode, func(t *testing.T) {
			result, err := Run(t.Context(), Options{
				Input: surveyTestInput(t), Client: &mixedTimeoutStreamer{}, Model: "fake", EndpointModel: "home",
				Timeout: 400 * time.Millisecond, RetryIncomplete: mode != "failover", FailoverIncomplete: mode != "retry",
			})
			// The runner assigns the selected home endpoint after Run returns.
			result.Model = "home"
			var inc *IncompleteRetryableError
			var rejection *llm.HTTPError
			if !errors.As(err, &inc) || !errors.As(err, &rejection) || rejection.StatusCode != 401 {
				t.Fatalf("lost retry or provider cause: %v", err)
			}
			if !result.TimedOut || result.Coverage == nil || result.Coverage.RunFailure == nil || result.Coverage.RunFailure.Classification != store.FailureTimeout ||
				result.Manifest.RunFailure == nil || result.Manifest.RunFailure.Classification != store.FailureTimeout ||
				len(result.EndpointLimits()) != 1 || !errors.Is(result.EndpointLimits()["home"], rejection) {
				t.Fatalf("coverage=%+v limits=%v err=%v", result.Coverage, result.EndpointLimits(), err)
			}
		})
	}
}

type blockDirectionStreamer struct{}

func (s *blockDirectionStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	switch {
	case strings.Contains(text, "plan the review"):
		out := `{"directions":[{"name":"data flow","focus":"check data flow","questions":["does input reach output?"]},{"name":"errors","focus":"check errors","questions":["are errors handled?"]}]}`
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", out) {
				if !yield(ev, nil) {
					return
				}
			}
		}
	case strings.Contains(text, "review direction 2"):
		return func(yield func(llm.Event, error) bool) {
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
		}
	case strings.Contains(text, "review direction"):
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", `{"findings":[]}`) {
				if !yield(ev, nil) {
					return
				}
			}
		}
	default:
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range terminalEvents("", "survey facts and open questions") {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestBudgetTimeoutNamesTimeoutForDirectionReviewer(t *testing.T) {
	const timeout = 300 * time.Millisecond
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: &blockDirectionStreamer{}, Model: "fake", Plan: "survey", Timeout: timeout, Artifacts: artifacts})
	if err != nil {
		t.Fatalf("partial timeout review returned error: %v", err)
	}
	if !result.TimedOut {
		t.Fatal("result not marked TimedOut")
	}
	assertTimeoutFailure(t, "failure", failureByAgent(t, result, "reviewer-d2").Error, timeout)
	assertTimeoutFailure(t, "agent report", agentReportByName(t, result, "reviewer-d2").Error, timeout)
	if len(result.IncompleteDirections) != 1 || !strings.HasPrefix(result.IncompleteDirections[0], "2. ") {
		t.Fatalf("incomplete directions = %#v", result.IncompleteDirections)
	}
}

type blockStageStreamer struct{ stage string }

func (s *blockStageStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	last := req.Messages[len(req.Messages)-1]
	text := ""
	for _, p := range last.Parts {
		text += p.Text
	}
	if strings.Contains(text, s.stage) {
		return func(yield func(llm.Event, error) bool) {
			<-ctx.Done()
			yield(llm.Event{}, ctx.Err())
		}
	}
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range terminalEvents("", "survey facts and open questions") {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestBudgetTimeoutNamesTimeoutForSurveyAndPlanner(t *testing.T) {
	const timeout = 200 * time.Millisecond
	for _, tc := range []struct {
		stage string
		agent string
	}{
		{"survey the change", "survey"},
		{"plan the review", "planner"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			artifacts, err := NewArtifacts()
			if err != nil {
				t.Fatal(err)
			}
			defer artifacts.Close()
			result, err := Run(context.Background(), Options{Input: surveyTestInput(t), Client: &blockStageStreamer{stage: tc.stage}, Model: "fake", Plan: "survey", Timeout: timeout, Artifacts: artifacts})
			if err == nil || !errors.Is(err, ErrReviewTimeout) {
				t.Fatalf("expected a review timeout error, got %v", err)
			}
			assertTimeoutFailure(t, "failure", failureByAgent(t, result, tc.agent).Error, timeout)
			assertTimeoutFailure(t, "agent report", agentReportByName(t, result, tc.agent).Error, timeout)
		})
	}
}

type blockRecheckStreamer struct{}

func (s *blockRecheckStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		<-ctx.Done()
		yield(llm.Event{}, ctx.Err())
	}
}

func recheckOnlyInput(t *testing.T) *source.ReviewInput {
	t.Helper()
	dir := t.TempDir()
	return &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{}, Prior: []source.PriorFinding{{Finding: findingForTest("f1")}}}
}

func TestBudgetTimeoutNamesTimeoutForRecheck(t *testing.T) {
	const timeout = 200 * time.Millisecond
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	result, err := Run(context.Background(), Options{Input: recheckOnlyInput(t), Client: &blockRecheckStreamer{}, Model: "fake", Plan: "groups", Timeout: timeout, Artifacts: artifacts})
	if err == nil || !errors.Is(err, ErrReviewTimeout) {
		t.Fatalf("expected a review timeout error, got %v", err)
	}
	assertTimeoutFailure(t, "failure", failureByAgent(t, result, "recheck").Error, timeout)
	assertTimeoutFailure(t, "agent report", agentReportByName(t, result, "recheck").Error, timeout)
}

func TestRecheckCanceledBySiblingFailureKeepsCanceled(t *testing.T) {
	dir := t.TempDir()
	file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}
	input := &source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir, MainDir: dir, Base: "base", Diff: &diff.Set{Files: []*diff.File{file}}, Prior: []source.PriorFinding{{Finding: findingForTest("f1")}}}
	result, err := Run(context.Background(), Options{Input: input, Client: &blockingRecheckStreamer{}, Model: "fake", Plan: "groups", Timeout: time.Minute})
	if err == nil || !strings.Contains(err.Error(), "every reviewer failed") {
		t.Fatalf("err %v", err)
	}
	recheck := failureByAgent(t, result, "recheck")
	if !strings.Contains(recheck.Error, "context canceled") || strings.Contains(recheck.Error, "timed out") {
		t.Fatalf("recheck failure = %q, want a plain cancellation", recheck.Error)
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

func TestTimeoutErrorNamesOnlyBudgetCancellations(t *testing.T) {
	newBudgetCtx := func(parent context.Context) (context.Context, context.CancelCauseFunc) {
		budgetCtx, cancel := context.WithCancelCause(parent)
		budget := newTimeBudget(parent, 90*time.Second, cancel)
		return context.WithValue(budgetCtx, budgetKey{}, budget), cancel
	}
	budgetCtx, cancelBudget := newBudgetCtx(context.Background())
	cancelBudget(ErrReviewTimeout)
	derived, cancelDerived := context.WithCancel(budgetCtx)
	defer cancelDerived()
	// A sibling stage cancels its own derived context before the budget fires.
	siblingBase, cancelSiblingBase := newBudgetCtx(context.Background())
	siblingCtx, cancelSibling := context.WithCancel(siblingBase)
	cancelSibling()
	cancelSiblingBase(ErrReviewTimeout)
	parentCtx, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	racingCtx, cancelRacing := newBudgetCtx(parentCtx)
	cancelRacing(ErrReviewTimeout)

	canceled := fmt.Errorf("reviewer group 2: %w", context.Canceled)
	const want = "timed out after 1m30s of active review time"
	cases := []struct {
		name    string
		ctx     context.Context
		err     error
		timeout time.Duration
		want    string
	}{
		{"budget", budgetCtx, canceled, 90 * time.Second, want},
		{"derived from budget", derived, canceled, 90 * time.Second, want},
		{"sibling cancel", siblingCtx, canceled, 90 * time.Second, "reviewer group 2: context canceled"},
		{"parent cancel", parentCtx, canceled, 90 * time.Second, "reviewer group 2: context canceled"},
		{"budget fired while parent canceled", racingCtx, canceled, 90 * time.Second, "reviewer group 2: context canceled"},
		{"other error under budget", budgetCtx, errors.New("api down"), 90 * time.Second, "api down"},
		{"deadline exceeded", budgetCtx, context.DeadlineExceeded, 90 * time.Second, context.DeadlineExceeded.Error()},
		{"no error", budgetCtx, nil, 90 * time.Second, ""},
	}
	for _, tc := range cases {
		got := timeoutError(tc.ctx, tc.err, tc.timeout)
		text := ""
		if got != nil {
			text = got.Error()
		}
		if text != tc.want {
			t.Fatalf("%s: timeoutError = %q, want %q", tc.name, text, tc.want)
		}
	}
	rewritten := timeoutError(budgetCtx, canceled, 90*time.Second)
	if !errors.Is(rewritten, ErrReviewTimeout) || errors.Is(rewritten, context.Canceled) {
		t.Fatalf("rewritten error must wrap ErrReviewTimeout only: %v", rewritten)
	}
}
