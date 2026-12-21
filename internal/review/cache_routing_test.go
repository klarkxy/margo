package review

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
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
	calls        atomic.Int32
	allowSurvey  bool
	expireBudget bool
}

func (s *missingEndpointStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	if s.calls.Add(1) == 1 && s.allowSurvey {
		return (&surveyRoleStreamer{}).Stream(ctx, req)
	}
	return func(yield func(llm.Event, error) bool) {
		if s.expireBudget {
			ctx.Value(budgetKey{}).(*timeBudget).fire()
		}
		yield(llm.Event{}, &llm.HTTPError{StatusCode: 404})
	}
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
				opts.Input.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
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

func TestWarm404AtBudgetExpiryKeepsGroupCoverage(t *testing.T) {
	client := &missingEndpointStreamer{expireBudget: true}
	opts := Options{Input: timeoutTestInput(t), Client: client, Model: "fake", Plan: "groups", Language: "zh", Timeout: time.Minute, Checkpoints: NewCheckpointStore(t.TempDir())}
	prior := findingForTest("f1")
	opts.Input.Prior = []source.PriorFinding{{Finding: prior}}
	for _, path := range []string{"zz/third.go", "zzz/fourth.go"} {
		f := *opts.Input.Diff.Files[1]
		f.Path = path
		opts.Input.Diff.Files = append(opts.Input.Diff.Files, &f)
	}
	groups := plan.Groups(opts.Input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	if len(groups) != 4 || groups[2].Paths()[0] != "zz/third.go" {
		t.Fatalf("unexpected grouping: %d groups", len(groups))
	}
	key := ComputeInputFingerprint(BuildCommon(opts.Input, opts.Language), opts, groups, false)
	cp := newCheckpointCoordinator(opts.Checkpoints, key, opts.Model, false)
	cp.recordReviewerDone("g:1", "reviewer-g1", nil, nil, AgentReport{Name: "reviewer-g1"})
	cp.recordReviewerDone("g:4", "reviewer-g4", nil, nil, AgentReport{Name: "reviewer-g4"})
	resolved := finding.Recheck{ID: prior.ID, Title: prior.Title, Status: finding.RecheckResolved, Note: "fixed"}
	cp.recordRecheckDone([]finding.Recheck{resolved}, AgentReport{Name: "recheck", Kind: "recheck"})
	res, err := Run(t.Context(), opts)
	if err != nil || !res.TimedOut || client.calls.Load() != 1 {
		t.Fatalf("timedOut=%v calls=%d err=%v", res.TimedOut, client.calls.Load(), err)
	}
	if len(res.Excluded) != 2 ||
		res.Excluded[0].Path != "z/z.go" || res.Excluded[0].Reason != diff.ExclusionAgentFailed ||
		res.Excluded[1].Path != "zz/third.go" || res.Excluded[1].Reason != diff.ExclusionTimedOut {
		t.Fatalf("unreviewed files: %+v", res.Excluded)
	}
	if len(res.Rechecks) != 1 || res.Rechecks[0] != resolved {
		t.Fatalf("restored rechecks: %+v", res.Rechecks)
	}
	if len(res.Agents) != 4 || res.Agents[3].Name != "recheck" ||
		res.Agents[0].Name != "reviewer-g1" || res.Agents[1].Name != "reviewer-g2" || res.Agents[2].Name != "reviewer-g4" {
		t.Fatalf("reports: %+v", res.Agents)
	}
}
