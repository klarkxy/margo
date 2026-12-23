package review

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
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

func TestRunPreservesByteIdenticalL0ToL2AcrossMultiLanguageGroups(t *testing.T) {
	goFile := &diff.File{
		Path: "a/handler.go", Status: diff.StatusModified, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{
			{Kind: diff.LineAdded, HeadLine: 1, Text: "package a"},
			{Kind: diff.LineAdded, HeadLine: 2, Text: strings.Repeat("// pad ", 4000)},
		}}},
	}
	pyFile := &diff.File{
		Path: "z/worker.py", Status: diff.StatusModified, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{
			{Kind: diff.LineAdded, HeadLine: 1, Text: "def run():"},
			{Kind: diff.LineAdded, HeadLine: 2, Text: "# " + strings.Repeat("pad ", 7000)},
		}}},
	}
	input := &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Repo rule wins."}},
		Diff:  &diff.Set{Files: []*diff.File{goFile, pyFile}},
	}
	var mu sync.Mutex
	var reqs []llm.Request
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		return terminalEvents("", `{"findings":[]}`)
	}}
	res, err := Run(t.Context(), Options{Input: input, Plan: "groups", Client: stream, Model: "fake", Language: "en"})
	if err != nil || len(res.Failures) != 0 {
		t.Fatalf("Run failed: err=%v failures=%+v", err, res.Failures)
	}
	if len(reqs) != 2 {
		t.Fatalf("expected 2 group requests, got %d", len(reqs))
	}
	if reqs[0].System != reqs[1].System {
		t.Fatal("L0 system prompt differed between Go and Python groups")
	}
	if reqs[0].Messages[0].Parts[0].Text != reqs[1].Messages[0].Parts[0].Text {
		t.Fatal("L1 repo prompt differed between Go and Python groups")
	}
	if reqs[0].Messages[0].Parts[1].Text != reqs[1].Messages[0].Parts[1].Text {
		t.Fatal("L2 change prompt differed between Go and Python groups")
	}
	if reqs[0].Messages[0].Parts[2].Text == reqs[1].Messages[0].Parts[2].Text {
		t.Fatal("L3 task prompt should differ between Go and Python groups")
	}
	sawGo, sawPy := false, false
	for _, r := range reqs {
		task := r.Messages[0].Parts[2].Text
		if strings.Contains(task, "# Go review checklist") && !strings.Contains(task, "# Python review checklist") {
			sawGo = true
		}
		if strings.Contains(task, "# Python review checklist") && !strings.Contains(task, "# Go review checklist") {
			sawPy = true
		}
	}
	if !sawGo || !sawPy {
		t.Fatalf("expected distinct Go and Python checklists in L3 tasks: sawGo=%v sawPy=%v", sawGo, sawPy)
	}
}

func TestRunSurveyAndDirectionsPreserveByteIdenticalL0ToL2Prefixes(t *testing.T) {
	goFile := &diff.File{
		Path: "api/auth.go", Status: diff.StatusModified, Added: 70,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "package api"}}}},
	}
	sqlFile := &diff.File{
		Path: "db/001_idx.sql", Status: diff.StatusAdded, Added: 70,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "CREATE INDEX idx ON users(email);"}}}},
	}
	input := &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Repo rules take priority."}},
		Diff:  &diff.Set{Files: []*diff.File{goFile, sqlFile}},
	}
	var mu sync.Mutex
	var reqs []llm.Request
	stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		last := req.Messages[len(req.Messages)-1].Parts
		task := last[len(last)-1].Text
		switch {
		case strings.Contains(task, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose\nAuth and index.\n2. Facts\napi/auth.go:1 and db/001_idx.sql:1.\n3. Open questions\nLocking and auth.")
		case strings.Contains(task, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"Auth","focus":"Verify api/auth.go","questions":["Does api/auth.go check tokens?"]},{"name":"Migration","focus":"Verify db/001_idx.sql","questions":["Does db/001_idx.sql lock writes?"]}]}`)
		default:
			return terminalEvents("", `{"findings":[]}`)
		}
	}}
	res, err := Run(t.Context(), Options{Input: input, Plan: "survey", Client: stream, Model: "fake", Language: "en"})
	if err != nil || len(res.Failures) != 0 {
		t.Fatalf("Run failed: err=%v failures=%+v", err, res.Failures)
	}
	if len(reqs) != 4 {
		t.Fatalf("expected 4 requests (survey + planner + 2 directions), got %d", len(reqs))
	}
	baseSys := reqs[0].System
	baseL1 := reqs[0].Messages[0].Parts[0].Text
	baseL2 := reqs[0].Messages[0].Parts[1].Text
	for i, r := range reqs {
		if r.System != baseSys {
			t.Fatalf("req[%d] L0 differs from survey", i)
		}
		if r.Messages[0].Parts[0].Text != baseL1 {
			t.Fatalf("req[%d] L1 differs from survey", i)
		}
		if r.Messages[0].Parts[1].Text != baseL2 {
			t.Fatalf("req[%d] L2 differs from survey", i)
		}
	}
	surveyTask := reqs[0].Messages[0].Parts[2].Text
	if !strings.Contains(surveyTask, `<rules for="api/auth.go">`) || !strings.Contains(surveyTask, `<rules for="db/001_idx.sql">`) {
		t.Fatalf("survey task missing multi-language checklists:\n%s", surveyTask)
	}
	sawGoDir, sawSQLDir := false, false
	for _, r := range reqs[2:] {
		task := r.Messages[len(r.Messages)-1].Parts[0].Text
		if strings.Contains(task, "# Go review checklist") && !strings.Contains(task, "# SQL and migration review checklist") {
			sawGoDir = true
		}
		if strings.Contains(task, "# SQL and migration review checklist") && !strings.Contains(task, "# Go review checklist") {
			sawSQLDir = true
		}
	}
	if !sawGoDir || !sawSQLDir {
		t.Fatalf("expected direction-specific Go and SQL checklists: sawGoDir=%v sawSQLDir=%v", sawGoDir, sawSQLDir)
	}
}
