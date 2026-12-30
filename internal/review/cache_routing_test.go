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

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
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
	rejection    *llm.HTTPError
}

func (s *missingEndpointStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	if s.calls.Add(1) == 1 && s.allowSurvey {
		return (&surveyRoleStreamer{}).Stream(ctx, req)
	}
	return func(yield func(llm.Event, error) bool) {
		if s.expireBudget {
			ctx.Value(budgetKey{}).(*timeBudget).fire()
		}
		if s.rejection != nil {
			yield(llm.Event{}, s.rejection)
		} else {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: 404})
		}
	}
}

func TestMissingModelStopsBeforeFanout(t *testing.T) {
	for _, stage := range []string{"survey", "planner"} {
		t.Run(stage, func(t *testing.T) {
			client := &missingEndpointStreamer{allowSurvey: stage == "planner"}
			opts := Options{Input: surveyTestInput(t), Client: client, Model: "fake", Plan: "survey", Language: "zh"}
			_, err := Run(t.Context(), opts)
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
		})
	}
}

func TestPlannerEndpointRejectionStopsBeforeFallback(t *testing.T) {
	for _, rejection := range []*llm.HTTPError{
		{StatusCode: 401},
		{StatusCode: 402},
		{StatusCode: 429, Body: "credits exhausted"},
		{StatusCode: 429, Body: "5-hour usage limit. Your quota will reset when the current 5-hour window ends."},
	} {
		client := &missingEndpointStreamer{allowSurvey: true, rejection: rejection}
		_, err := Run(t.Context(), Options{Input: surveyTestInput(t), Client: client, Model: "fake", Plan: "survey"})
		if !errors.Is(err, rejection) || client.calls.Load() != 2 {
			t.Fatalf("planner rejection %v: got %v after %d calls, expected original failure after survey and planner", rejection, err, client.calls.Load())
		}
	}
	if endpointBlocksFallback(&llm.HTTPError{StatusCode: 400}) {
		t.Fatal("task-specific errors should still allow the general reviewer")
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

func TestEffortScopedStageAlignmentAcrossProtocols(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  string
		model     string
		intensity string
		explicit  string
		want      map[reviewStage]string
	}{
		{
			name:      "responses default medium aligns survey and planner",
			protocol:  llm.ProtocolOpenAIResponses,
			model:     "gpt-5",
			intensity: store.IntensityLight,
			want: map[reviewStage]string{
				stageSurvey:             "medium",
				stagePlanner:            "medium",
				stageReviewer:           "medium",
				stageRecheck:            "medium",
				stageConservativeFilter: "medium",
			},
		},
		{
			name:      "responses heavy aligns all stages to high",
			protocol:  llm.ProtocolOpenAIResponses,
			model:     "gpt-5",
			intensity: store.IntensityHeavy,
			want: map[reviewStage]string{
				stageSurvey:             "high",
				stagePlanner:            "high",
				stageReviewer:           "high",
				stageRecheck:            "high",
				stageConservativeFilter: "high",
			},
		},
		{
			name:      "anthropic heavy aligns all stages to high",
			protocol:  llm.ProtocolAnthropic,
			model:     "claude-sonnet-4-5",
			intensity: store.IntensityHeavy,
			want: map[reviewStage]string{
				stageSurvey:             "high",
				stagePlanner:            "high",
				stageReviewer:           "high",
				stageRecheck:            "high",
				stageConservativeFilter: "high",
			},
		},
		{
			name:      "anthropic explicit high preserved on filter",
			protocol:  llm.ProtocolAnthropic,
			model:     "claude-sonnet-4-5",
			intensity: store.IntensityLight,
			explicit:  "high",
			want: map[reviewStage]string{
				stageSurvey:             "high",
				stagePlanner:            "high",
				stageReviewer:           "high",
				stageRecheck:            "high",
				stageConservativeFilter: "high",
			},
		},
		{
			name:      "openai chat keeps stage-tiered efforts",
			protocol:  llm.ProtocolOpenAIChat,
			model:     "gateway/model",
			intensity: store.IntensityHeavy,
			want: map[reviewStage]string{
				stageSurvey:             "low",
				stagePlanner:            "medium",
				stageReviewer:           "high",
				stageRecheck:            "high",
				stageConservativeFilter: "low",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &llm.Client{Provider: llm.Provider{Name: "provider", Protocol: tc.protocol}}
			opts := Options{Client: client, Model: tc.model, Effort: tc.explicit, Intensity: tc.intensity}
			for _, stage := range []reviewStage{stageSurvey, stagePlanner, stageReviewer, stageRecheck} {
				if got := opts.stageEffort(tc.explicit, stage); got != tc.want[stage] {
					t.Errorf("stageEffort(%s) = %q, want %q", stage, got, tc.want[stage])
				}
			}
			slot := agentSlot{Endpoint: opts.homeEndpoint()}
			if got := opts.filterEffort(slot); got != tc.want[stageConservativeFilter] {
				t.Errorf("filterEffort() = %q, want %q", got, tc.want[stageConservativeFilter])
			}
			for _, origin := range []reviewStage{stageSurvey, stagePlanner, stageReviewer} {
				if got := opts.filterEffortForHistory(slot, origin); got != tc.want[origin] {
					t.Errorf("filterEffortForHistory(%s) = %q, want %q", origin, got, tc.want[origin])
				}
			}
		})
	}
}

type heavyGateCheckStreamer struct {
	d1Started       chan struct{}
	d1Release       chan struct{}
	d2Started       chan struct{}
	dirCount        atomic.Int32
	d2BeforeD1      atomic.Bool
	dropPlannerOnce atomic.Bool
}

func (s *heavyGateCheckStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		task := req.Messages[len(req.Messages)-1].Parts
		text := task[len(task)-1].Text
		switch {
		case strings.Contains(text, "plan the review"):
			if s.dropPlannerOnce.CompareAndSwap(true, false) {
				yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
				return
			}
			events := terminalEvents("", `{"directions":[{"name":"a","focus":"a","questions":["a?"]},{"name":"b","focus":"b","questions":["b?"]}]}`)
			events[1].Usage.CacheRead = 1000
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
		case strings.Contains(text, "review direction"):
			if s.dirCount.Add(1) == 1 {
				close(s.d1Started)
				select {
				case <-s.d1Release:
				case <-ctx.Done():
					yield(llm.Event{}, ctx.Err())
					return
				}
			} else {
				select {
				case <-s.d1Release:
				default:
					s.d2BeforeD1.Store(true)
				}
				close(s.d2Started)
			}
			for _, ev := range terminalEvents("", `{"findings":[]}`) {
				if !yield(ev, nil) {
					return
				}
			}
		default:
			events := terminalEvents("", "survey summary")
			events[1].Usage.CacheRead = 1000
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

func TestHeavyIntensityPlannerReviewerEffortMismatchKeepsLaunchGate(t *testing.T) {
	st := &heavyGateCheckStreamer{
		d1Started: make(chan struct{}),
		d1Release: make(chan struct{}),
		d2Started: make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type runOutcome struct {
		res Result
		err error
	}
	done := make(chan runOutcome, 1)
	go func() {
		res, err := Run(ctx, Options{
			Input:       surveyTestInput(t),
			Client:      st,
			Model:       "gateway/model",
			Plan:        "survey",
			Intensity:   store.IntensityHeavy,
			Concurrency: 2,
		})
		done <- runOutcome{res, err}
	}()
	select {
	case <-st.d1Started:
	case out := <-done:
		t.Fatalf("Run exited before d1 started: err=%v failures=%+v", out.err, out.res.Failures)
	case <-ctx.Done():
		t.Fatal("timed out waiting for d1")
	}
	select {
	case <-st.d2Started:
		t.Fatal("d2 started concurrently despite planner(medium) != reviewer(high) effort mismatch")
	case <-time.After(40 * time.Millisecond):
	}
	close(st.d1Release)
	out := <-done
	if out.err != nil || len(out.res.Failures) != 0 || len(out.res.IncompleteDirections) != 0 {
		t.Fatalf("Run failed: err=%v failures=%+v incomplete=%v", out.err, out.res.Failures, out.res.IncompleteDirections)
	}
	select {
	case <-st.d2Started:
	default:
		t.Fatal("d2 never started after d1 released launchGate")
	}
	if got := st.dirCount.Load(); got != 2 {
		t.Fatalf("dirCount = %d, want 2", got)
	}
	if st.d2BeforeD1.Load() {
		t.Fatal("d2 bypassed launchGate before d1 emitted first response")
	}
}

func TestPlannerStreamDropOnNonEffortScopedKeepsLaunchGate(t *testing.T) {
	st := &heavyGateCheckStreamer{
		d1Started: make(chan struct{}),
		d1Release: make(chan struct{}),
		d2Started: make(chan struct{}),
	}
	st.dropPlannerOnce.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type runOutcome struct {
		res Result
		err error
	}
	done := make(chan runOutcome, 1)
	go func() {
		res, err := Run(ctx, Options{
			Input:       surveyTestInput(t),
			Client:      st,
			Model:       "gateway/model",
			Plan:        "survey",
			Intensity:   store.IntensityLight, // configured planner=medium, reviewer=medium, but drop steps planner down
			Concurrency: 2,
		})
		done <- runOutcome{res, err}
	}()
	select {
	case <-st.d1Started:
	case out := <-done:
		t.Fatalf("Run exited before d1 started: err=%v failures=%+v", out.err, out.res.Failures)
	case <-ctx.Done():
		t.Fatal("timed out waiting for d1")
	}
	select {
	case <-st.d2Started:
		t.Fatal("d2 started concurrently despite planner stream drop stepping down effort")
	case <-time.After(40 * time.Millisecond):
	}
	close(st.d1Release)
	out := <-done
	if out.err != nil || len(out.res.Failures) != 0 || len(out.res.IncompleteDirections) != 0 {
		t.Fatalf("Run failed: err=%v failures=%+v incomplete=%v", out.err, out.res.Failures, out.res.IncompleteDirections)
	}
	select {
	case <-st.d2Started:
	default:
		t.Fatal("d2 never started after d1 released launchGate")
	}
	if got := st.dirCount.Load(); got != 2 {
		t.Fatalf("dirCount = %d, want 2", got)
	}
	if st.d2BeforeD1.Load() {
		t.Fatal("d2 bypassed launchGate before d1 emitted first response")
	}
}
