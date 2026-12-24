package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

const overflowSurveyText = "survey facts and open questions"

type overflowHomeStreamer struct {
	release <-chan struct{}
}

func (s *overflowHomeStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	text := lastText(req)
	return func(yield func(llm.Event, error) bool) {
		out := overflowSurveyText
		switch {
		case strings.Contains(text, "plan the review"):
			out = `{"directions":[{"name":"first","focus":"f","questions":["q"]},{"name":"second","focus":"f","questions":["q"]}]}`
		case strings.Contains(text, "review direction"):
			if !yield(llm.Event{Kind: llm.EventReasoningDelta, Text: "working"}, nil) {
				return
			}
			select {
			case <-s.release:
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			}
			out = `{"findings":[]}`
		}
		for _, ev := range terminalEvents("", out) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

type overflowSpareStreamer struct {
	mu       sync.Mutex
	requests []llm.Request
	seen     chan struct{}
	once     sync.Once
	fail     bool
}

func (s *overflowSpareStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	s.once.Do(func() { close(s.seen) })
	return func(yield func(llm.Event, error) bool) {
		if s.fail {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 400})
			return
		}
		for _, ev := range terminalEvents("", `{"findings":[]}`) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func lastText(req llm.Request) string {
	text := ""
	for _, p := range req.Messages[len(req.Messages)-1].Parts {
		text += p.Text
	}
	return text
}

func runOverflowReview(t *testing.T, spare *overflowSpareStreamer, retryIncomplete bool) (Result, error) {
	t.Helper()
	release := make(chan struct{})
	go func() {
		select {
		case <-spare.seen:
		case <-time.After(5 * time.Second):
		}
		close(release)
	}()
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	pool := NewWorkerPool(2)
	pool.SetPolicy(2, nil, func(endpoint string) int { return 1 })
	return Run(context.Background(), Options{
		Input:              surveyTestInput(t),
		Client:             &overflowHomeStreamer{release: release},
		Model:              "home-model",
		EndpointModel:      "home",
		Plan:               "survey",
		Pool:               pool,
		Overflow:           []Endpoint{{Name: "spare", Client: spare, Model: "spare-model", Effort: "low"}, {Name: "home", Client: spare}},
		FailoverIncomplete: retryIncomplete,
		Artifacts:          artifacts,
	})
}

func TestOverflowRunsDirectionOnSpareModelWhenHomeIsFull(t *testing.T) {
	spare := &overflowSpareStreamer{seen: make(chan struct{})}
	result, err := runOverflowReview(t, spare, false)
	if err != nil {
		t.Fatalf("%v failures=%v", err, result.Failures)
	}
	if len(spare.requests) != 1 {
		t.Fatalf("spare requests = %d, want 1", len(spare.requests))
	}
	req := spare.requests[0]
	if req.Model != "spare-model" || req.Effort != "low" {
		t.Fatalf("spare request model=%q effort=%q", req.Model, req.Effort)
	}
	if len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || req.Messages[1].Parts[0].Text != overflowSurveyText {
		t.Fatalf("spilled direction did not start from the survey summary: %#v", req.Messages)
	}
	if !strings.Contains(lastText(req), "review direction") {
		t.Fatalf("spare request is not a direction: %q", lastText(req))
	}
	spilled := 0
	for _, a := range result.Agents {
		if a.Kind == "reviewer" && a.Model == "spare" {
			spilled++
		}
		if a.Kind != "reviewer" && a.Model != "" {
			t.Fatalf("%s ran on %q; survey and planner must stay on the home model", a.Name, a.Model)
		}
	}
	if spilled != 1 {
		t.Fatalf("spilled reviewers = %d, agents=%+v", spilled, result.Agents)
	}
}

func TestOverflowFailureIsAttributedToSpareModel(t *testing.T) {
	spare := &overflowSpareStreamer{seen: make(chan struct{}), fail: true}
	_, err := runOverflowReview(t, spare, true)
	var incomplete *IncompleteRetryableError
	if !errors.As(err, &incomplete) {
		t.Fatalf("err = %v, want IncompleteRetryableError", err)
	}
	failures := EndpointFailures(err, "home")
	var httpErr *llm.HTTPError
	if len(failures) != 1 || !errors.As(failures["spare"], &httpErr) || httpErr.StatusCode != 400 {
		t.Fatalf("failures = %v", failures)
	}
}

func TestEndpointFailuresDefaultsToHome(t *testing.T) {
	homeErr := &llm.HTTPError{StatusCode: 503}
	spareErr := &llm.StreamClosedError{}
	err := errors.Join(
		errors.New("plain"),
		&EndpointError{Endpoint: "spare", Err: spareErr},
	)
	got := EndpointFailures(errors.Join(err, homeErr), "home")
	if len(got) != 2 || got["spare"] != error(spareErr) || got["home"] == nil {
		t.Fatalf("got %v", got)
	}
}

func TestResumedAgentReturnsToItsCheckpointModel(t *testing.T) {
	cp := &checkpointCoordinator{endpoint: "home"}
	cp.cp.InProgressAgents = map[string]agent.TurnCheckpoint{"reviewer-d1": {Model: "spare", CompletedTurns: 3}}
	spare := &overflowSpareStreamer{seen: make(chan struct{})}
	pool := NewWorkerPool(2)
	pool.SetPolicy(2, nil, func(endpoint string) int { return 1 })
	opts := Options{Model: "home-model", EndpointModel: "home", Pool: pool, Overflow: []Endpoint{{Name: "spare", Client: spare, Model: "spare-model"}}}
	slot, err := acquireAgentSlot(context.Background(), opts, cp, "reviewer-d1", priorityFanout, true)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.release()
	if slot.Name != "spare" || !slot.spilled {
		t.Fatalf("slot = %+v, want resumed agent on spare", slot)
	}
	other, err := acquireAgentSlot(context.Background(), opts, cp, "reviewer-d2", priorityFanout, true)
	if err != nil {
		t.Fatal(err)
	}
	defer other.release()
	if other.Name != "home" || other.spilled {
		t.Fatalf("other = %+v, want home", other)
	}
}

func TestEndpointFailuresPreservesTransportErrorWrappers(t *testing.T) {
	homeTransport := &llm.TransportError{Err: io.ErrUnexpectedEOF}
	spareTransport := &llm.TransportError{Err: io.EOF}
	wrapped := &IncompleteRetryableError{
		FailedAgents: []string{"reviewer-d1", "reviewer-d2"},
		Cause: errors.Join(
			fmt.Errorf("direction 1: %w", homeTransport),
			fmt.Errorf("direction 2: %w", &EndpointError{Endpoint: "spare", Err: spareTransport}),
		),
	}
	got := EndpointFailures(wrapped, "home")
	var gotHome, gotSpare *llm.TransportError
	if !errors.As(got["home"], &gotHome) || gotHome != homeTransport {
		t.Fatalf("home cause lost *llm.TransportError wrapper: %#v", got["home"])
	}
	if !errors.As(got["spare"], &gotSpare) || gotSpare != spareTransport {
		t.Fatalf("spare cause lost *llm.TransportError wrapper: %#v", got["spare"])
	}
}
