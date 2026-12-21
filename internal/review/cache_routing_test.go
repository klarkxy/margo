package review

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
)

func TestReviewSessionScopedToChange(t *testing.T) {
	input := surveyTestInput(t)
	run := func() string {
		t.Helper()
		client := &surveyRoleStreamer{}
		if _, err := Run(t.Context(), Options{Input: input, Client: client, Model: "fake"}); err != nil {
			t.Fatal(err)
		}
		if len(client.requests) != 4 {
			t.Fatalf("got %d requests", len(client.requests))
		}
		id := client.requests[0].SessionID
		for _, req := range client.requests {
			if id == "" || req.SessionID != id {
				t.Fatalf("session changed %q -> %q", id, req.SessionID)
			}
		}
		return id
	}
	first := run()
	if run() != first {
		t.Fatal("same review changed routing key")
	}
	input.Diff.Files[0].Hunks[0].Lines[0].Text = "package changed"
	if run() == first {
		t.Fatal("distinct reviews with identical rules shared a routing key")
	}
}

type missingEndpointStreamer struct {
	calls       atomic.Int32
	allowSurvey bool
}

func (s *missingEndpointStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	if s.calls.Add(1) == 1 && s.allowSurvey {
		return (&surveyRoleStreamer{}).Stream(ctx, req)
	}
	return func(yield func(llm.Event, error) bool) { yield(llm.Event{}, &llm.HTTPError{StatusCode: 404}) }
}

func TestMissingModelStopsBeforeFanout(t *testing.T) {
	for _, stage := range []string{"survey", "planner", "groups", "resume"} {
		t.Run(stage, func(t *testing.T) {
			client := &missingEndpointStreamer{allowSurvey: stage == "planner"}
			opts := Options{Input: surveyTestInput(t), Client: client, Model: "fake", Plan: "survey", Language: "zh"}
			if stage == "groups" || stage == "resume" {
				opts.Input = timeoutTestInput(t)
				opts.Plan = "groups"
			}
			if stage == "resume" {
				third := *opts.Input.Diff.Files[1]
				third.Path = "zz/third.go"
				opts.Input.Diff.Files = append(opts.Input.Diff.Files, &third)
				opts.Checkpoints = NewCheckpointStore(t.TempDir())
				groups := plan.Groups(opts.Input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
				key := ComputeInputFingerprint(BuildCommon(opts.Input, opts.Language), opts, groups, false)
				cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
				cp.recordReviewerDone("g:1", "reviewer-g1", nil, nil, AgentReport{Name: "reviewer-g1"})
				_, save := cp.agentHooks("reviewer-g2", 0, opts.Model)
				save(agent.TurnCheckpoint{Model: opts.Model, CompletedTurns: 1, Messages: []llm.Message{llm.TextMessage("user", "resume")}})
			}
			res, err := Run(t.Context(), opts)
			var e *llm.HTTPError
			if !errors.As(err, &e) || e.StatusCode != 404 {
				t.Fatalf("model error lost: %v", err)
			}
			want := int32(1)
			if stage == "planner" {
				want++
			}
			if client.calls.Load() != want {
				t.Fatalf("got %d requests, want %d", client.calls.Load(), want)
			}
			if stage == "resume" && (len(res.Agents) != 2 || res.Agents[1].Name != "reviewer-g2" || res.Agents[1].Stats.Turns != 2) {
				t.Fatalf("resume reports: %+v", res.Agents)
			}
		})
	}
}
