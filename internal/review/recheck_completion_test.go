package review

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestRecheckLimitRejectsResolvedAndRetriesCleanly(t *testing.T) {
	for _, cleanRound := range []bool{false, true} {
		for _, retry := range []bool{false, true} {
			input := recheckOnlyInput(t)
			read := toolCallEvents("r", "read_file", `{"path":"a.go"}`)
			read = append(read[:len(read)-1], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 950}}, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
			client := &sequenceStreamer{responses: [][]llm.Event{
				read, terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"unsafe decision"}]}`),
			}}
			if cleanRound {
				client.responses = append([][]llm.Event{wrapUpRead("before-limit", llm.Usage{UncachedInput: 10, Output: 2})}, client.responses...)
			}
			opts := Options{Input: input, Client: client, Model: "fake", ContextWindow: 1000, Language: "en", RetryIncomplete: retry, Checkpoints: NewCheckpointStore(t.TempDir())}
			key := ComputeInputFingerprint(BuildCommonWithBudget(input, "en", 1000), opts)
			res, err := Run(t.Context(), opts)
			var inc *IncompleteRetryableError
			if retry && (!errors.As(err, &inc) || !slices.Equal(inc.FailedAgents, []string{"recheck"})) || !retry && err != nil {
				t.Fatalf("retry=%v: %v", retry, err)
			}
			if len(res.Rechecks) != 1 || !res.Rechecks[0].ExecutionFailed || res.Rechecks[0].Status != finding.RecheckUnclear || res.Rechecks[0].Note != "" ||
				len(res.Failures) != 1 || !res.Agents[0].Failed || res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureBudget {
				t.Fatalf("unsafe result: rechecks=%+v reports=%+v coverage=%+v", res.Rechecks, res.Agents, res.Coverage)
			}
			saved, err := opts.Checkpoints.Load(key)
			// The first round can already hit the context fuse. In that case
			// there is no clean snapshot to write. A previous round must be
			// explicitly retired, leaving no expired turn or unsafe decision.
			if len(client.requests) != len(client.responses) || client.requests[len(client.requests)-1].ToolChoice != llm.ToolChoiceNone {
				t.Fatalf("incorrect forced final turn: %d calls", len(client.requests))
			}
			if !cleanRound {
				if err != nil || saved != nil {
					t.Fatalf("first fused round created a checkpoint: %+v err=%v", saved, err)
				}
			} else if err != nil || saved == nil || saved.RecheckDone || saved.RecheckReport != nil || len(saved.Rechecks) != 0 || len(saved.InProgressAgents) != 0 {
				t.Fatalf("polluted recheck checkpoint: %+v err=%v", saved, err)
			}
			next := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[{"id":"f1","status":"open","note":"checked"}]}`)}}
			opts.Client = next
			fresh, err := Run(t.Context(), opts)
			if err != nil || len(next.requests) != 1 || next.requests[0].ToolChoice != "" || fresh.Rechecks[0].Status != finding.RecheckOpen {
				t.Fatalf("retry did not restart cleanly: %+v err=%v", fresh.Rechecks, err)
			}
		}
	}
}

func TestRecheckRepairsCoverageInPlace(t *testing.T) {
	const repaired = `{"rechecks":[{"id":"f1","status":"open"},{"id":"f2","status":"resolved","note":"fixed"}]}`
	for _, tc := range []struct {
		name, first string
		exhaust     bool
	}{
		{"omitted", `{"rechecks":[{"id":"f1","status":"open"}]}`, false},
		{"conflict", `{"rechecks":[{"id":"f1","status":"open"},{"id":"f2","status":"resolved"},{"id":"f2","status":"open"}]}`, false},
		{"case-variant invalid status", `{"rechecks":[{"id":"f1","status":"open"},{"id":"f2","status":"open","Status":"pending"}]}`, false},
		{"still missing", `{"rechecks":[{"id":"f1","status":"open"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := recheckOnlyInput(t)
			in.Prior = append(in.Prior, source.PriorFinding{Finding: findingForTest("f2")})
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", tc.first)}}
			if !tc.exhaust {
				client.responses = append(client.responses, terminalEvents("", repaired))
			}
			res, err := Run(t.Context(), Options{Input: in, Client: client, Model: "fake", Language: "en", RetryIncomplete: true})
			if len(client.requests) < 2 {
				t.Fatalf("no in-place correction: %v", err)
			}
			first, next := client.requests[0], client.requests[1]
			prefix := len(first.Messages)
			if len(next.Messages) != prefix+2 || !reflect.DeepEqual(next.Messages[:prefix], first.Messages) ||
				!strings.Contains(lastText(next), "f2") || !strings.Contains(lastText(next), "complete") {
				t.Fatal("correction did not retain the conversation or identify the missing decision")
			}
			if tc.exhaust {
				if !errors.Is(err, errIncompleteRecheck) || len(client.requests) != 3 || len(res.Rechecks) != 2 ||
					res.Rechecks[0].ExecutionFailed || !res.Rechecks[1].ExecutionFailed || !(store.Draft{Rechecks: res.Rechecks}).BlocksAutoPost() {
					t.Fatalf("unsafe fallback: err=%v calls=%d items=%+v", err, len(client.requests), res.Rechecks)
				}
				return
			}
			if err != nil || len(client.requests) != 2 || len(res.Rechecks) != 2 || res.Rechecks[0].Status != finding.RecheckOpen ||
				res.Rechecks[1].Status != finding.RecheckResolved || res.Coverage.IsIncomplete() {
				t.Fatalf("repaired batch: err=%v calls=%d items=%+v", err, len(client.requests), res.Rechecks)
			}
		})
	}
}

func TestRecheckPartialBatchKeepsCompletedWorkAndRetriesOnlyRecheck(t *testing.T) {
	input := truncationTestInput(t)
	input.Prior = []source.PriorFinding{{Finding: findingForTest("good")}, {Finding: findingForTest("missing")}, {Finding: findingForTest("duplicate")}}
	opts := Options{Input: input, Model: "fake", Language: "en", Checkpoints: NewCheckpointStore(t.TempDir())}
	opts.Client = &routeStreamer{handler: func(req llm.Request) []llm.Event {
		task := lastText(req)
		switch {
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", directionsJSON(1))
		case strings.Contains(task, "review direction"):
			return terminalEvents("", `{"findings":[{"kind":"bug","severity":"info","path":"a.go","start_line":1,"end_line":1,"title":"retained","scenario":"retained scenario","evidence":[]}]}`)
		case strings.Contains(task, "rechecker"):
			return terminalEvents("", `{"rechecks":[{"id":"good","status":"resolved","note":"fixed"},{"id":"duplicate","status":"open"},{"id":"duplicate","status":"resolved"}]}`)
		default:
			return terminalEvents("", "Survey facts.")
		}
	}}
	res, err := Run(t.Context(), opts)
	if err != nil || len(res.Rechecks) != 3 || len(res.Findings) != 1 || res.Coverage.CompletedDirections != 1 || !res.Coverage.IsIncomplete() {
		t.Fatalf("err=%v rechecks=%+v findings=%+v coverage=%+v", err, res.Rechecks, res.Findings, res.Coverage)
	}
	if good := res.Rechecks[0]; good.ExecutionFailed || good.Status != finding.RecheckResolved || good.Note != "fixed" {
		t.Fatalf("lost completed decision %+v", good)
	}
	for _, missing := range res.Rechecks[1:] {
		if !missing.ExecutionFailed || missing.Status != finding.RecheckUnclear {
			t.Fatalf("unsafe incomplete decision %+v", missing)
		}
	}
	draft := store.Draft{Rechecks: res.Rechecks}
	if !draft.BlocksAutoPost() || sink.Verdict(draft, nil) == sink.VerdictApproved {
		t.Fatal("failed placeholders alone must prevent approval and auto-post")
	}
	// A canceled retry may still receive a well-formed reply. It must
	// neither settle the recheck nor discard the completed direction.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	late := false
	opts.Client = &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
		late = strings.Contains(lastText(req), "rechecker")
		cancel()
		return terminalEvents("", `{"rechecks":[{"id":"good","status":"resolved"},{"id":"missing","status":"resolved"},{"id":"duplicate","status":"resolved"}]}`), nil
	}}
	if _, err := Run(ctx, opts); !late || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled recheck: reached=%t err=%v", late, err)
	}
	key := ComputeInputFingerprint(BuildCommonWithBudget(input, "en", effectiveContextWindow(opts.Model, 0)), opts)
	if saved, err := opts.Checkpoints.Load(key); err != nil || saved == nil || saved.RecheckDone || len(saved.Rechecks) != 0 || len(saved.CompletedReviewers) != 1 {
		t.Fatalf("late reply changed saved progress: %+v err=%v", saved, err)
	}
	next := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[{"id":"good","status":"resolved"},{"id":"missing","status":"unclear"},{"id":"duplicate","status":"open"}]}`)}}
	opts.Client = next
	fresh, err := Run(t.Context(), opts)
	if err != nil || len(next.requests) != 1 || !strings.Contains(lastText(next.requests[0]), "rechecker") || fresh.Coverage.ReusedDirections != 1 ||
		fresh.Coverage.IsIncomplete() || fresh.Rechecks[1].ExecutionFailed || len(fresh.Findings) != 1 {
		t.Fatalf("bad retry: err=%v calls=%d coverage=%+v rechecks=%+v", err, len(next.requests), fresh.Coverage, fresh.Rechecks)
	}
	if saved, err := opts.Checkpoints.Load(key); err != nil || saved != nil {
		t.Fatalf("successful repair did not retire checkpoint: %+v err=%v", saved, err)
	}
}

func TestRecheckDiscardsInvalidSavedDecision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stats  agent.Stats
		failed bool
		status string
	}{
		{"turn limit", agent.Stats{StopReason: agent.StopReasonTurns}, false, finding.RecheckResolved},
		{"limit reminder", agent.Stats{LimitReminderFired: true}, false, finding.RecheckResolved},
		{"execution failed", agent.Stats{}, true, finding.RecheckUnclear},
		{"failed stats", agent.Stats{Failed: true}, false, finding.RecheckResolved},
		{"invalid decision", agent.Stats{}, false, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := recheckOnlyInput(t)
			cp := newCheckpointCoordinator(NewCheckpointStore(t.TempDir()), strings.Repeat("c", 64), "fake", false)
			cp.recordRecheckDone([]finding.Recheck{{ID: "f1", Status: tc.status, ExecutionFailed: tc.failed}}, AgentReport{Name: "recheck", Stats: tc.stats})
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[{"id":"f1","status":"open"}]}`)}}
			opts := Options{Input: input, Client: client, Model: "fake", Pool: NewWorkerPool(1)}
			for range 2 {
				out := runRecheckWithCheckpoint(t.Context(), opts, CommonPrompts{}, nil, nil, cp, nil, func(string, llm.Usage) {}, nil)
				if out.err != nil || len(out.rechecks) != 1 || out.rechecks[0].Status != finding.RecheckOpen || len(client.requests) != 1 {
					t.Fatalf("recheck result=%+v calls=%d", out, len(client.requests))
				}
			}
		})
	}
}

func TestIdenticalRecheckResponsesCollapse(t *testing.T) {
	for _, target := range []bool{false, true} {
		const answer = `{"id":"f1","status":"open","note":"still open","evidence":{"path":"a.go","line":1}}`
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[`+answer+","+answer+`]}`)}}
		res, err := Run(t.Context(), Options{TargetOnly: target, Input: recheckOnlyInput(t), Client: client, Model: "fake", RetryIncomplete: true})
		if err != nil || len(client.requests) != 1 || len(res.Failures) != 0 || len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed || res.Rechecks[0].Note != "still open" {
			t.Fatalf("target=%v got %+v, %v", target, res.Rechecks, err)
		}
	}
}

func TestIncompleteRecheckAttributedToOverflow(t *testing.T) {
	pool := NewWorkerPool(2)
	pool.SetPolicy(2, nil, func(string) int { return 1 })
	release := pool.TryAcquire("home")
	if release == nil {
		t.Fatal("could not occupy home endpoint")
	}
	defer release()
	spare := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[]}`)}}
	opts := Options{
		Input: recheckOnlyInput(t), Pool: pool, Model: "home", Client: &errorStreamer{err: errors.New("unexpected home request")},
		Overflow: []Endpoint{{Name: "spare", Model: "spare", Client: spare}},
	}
	out := runRecheckWithCheckpoint(t.Context(), opts, CommonPrompts{}, nil, nil, nil, nil, func(string, llm.Usage) {}, nil)
	failures := EndpointFailures(out.err, "home")
	if !errors.Is(failures["spare"], errIncompleteRecheck) || len(failures) != 1 || len(spare.requests) != 1 {
		t.Fatalf("recheck was not attributed to the worker endpoint: %+v, %v", out, failures)
	}
}

func TestPlannerProviderFailureCannotFallBackToApprovedReview(t *testing.T) {
	for _, cause := range []error{
		&llm.StreamBreakerError{Drops: 3},
		&llm.RequestError{Err: errors.New("certificate rejected")},
		&llm.StreamError{Type: "invalid_request_error"},
		&llm.TransportError{Err: context.DeadlineExceeded},
	} {
		client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
			if strings.Contains(lastText(req), "plan the review") {
				return nil, cause
			}
			if strings.Contains(lastText(req), "review direction") {
				t.Error("planner failure was converted to a generic direction")
			}
			return terminalEvents("", "## Facts\nCode changed.\n## Risks\nBoundary cases.\n## Open questions\nNone."), nil
		}}
		res, err := Run(t.Context(), Options{Input: surveyTestInput(t), Client: client, Model: "fake"})
		if !errors.Is(err, cause) || res.Coverage == nil || !res.Coverage.IsIncomplete() {
			t.Fatalf("cause=%v error=%v coverage=%+v", cause, err, res.Coverage)
		}
	}
}

func TestRecheckValidationSurvivesRestartAndRejectsLegacyDecisions(t *testing.T) {
	// A matching version still needs a report proving completion.
	for _, version := range []int{0, recheckValidationVersion, recheckValidationVersion + 1} {
		for _, status := range []string{finding.RecheckUnclear, finding.RecheckResolved} {
			input := recheckOnlyInput(t)
			store := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("d", 64)
			old := &Checkpoint{Version: checkpointFormatVersion, Key: key, RecheckDone: true, RecheckValidationVersion: version,
				Rechecks: []finding.Recheck{{ID: "f1", Status: status}}, SurveyDone: true, SurveyText: "keep survey",
				CompletedReviewers: map[string]CompletedReviewer{"d:1": {Report: AgentReport{Name: "reviewer-d1"}}}}
			if version != recheckValidationVersion {
				old.RecheckReport = &AgentReport{Name: "recheck"}
			}
			if err := store.Save(old); err != nil {
				t.Fatal(err)
			}
			cp := newCheckpointCoordinator(store, key, "fake", false)
			if _, _, ok := cp.completedRecheck(input.Prior); ok {
				t.Fatal("unverified legacy decision reused")
			}
			saved, err := store.Load(key)
			if err != nil || saved == nil || saved.RecheckDone || !saved.SurveyDone || len(saved.CompletedReviewers) != 1 {
				t.Fatalf("unrelated progress lost: %+v err=%v", saved, err)
			}
			cp.recordRecheckDone([]finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear}}, AgentReport{Name: "recheck"})
			restarted := newCheckpointCoordinator(store, key, "fake", false)
			if got, _, ok := restarted.completedRecheck(input.Prior); !ok || len(got) != 1 || got[0].Status != finding.RecheckUnclear {
				t.Fatalf("new checked decision not reusable after restart: %+v", got)
			}
		}
	}
}

func TestTargetOnlyMissingOrAmbiguousDecisionFails(t *testing.T) {
	for _, reply := range []string{
		`{"rechecks":[]}`,
		`{"rechecks":[{"id":"wrong","status":"resolved"}]}`,
		`{"rechecks":[{"id":"f1","status":"resolved"},{"id":"f1","status":"open"},{"id":"f1","status":"resolved"}]}`,
		`{"rechecks":[{"id":"f1","status":"open","note":"a"},{"id":"f1","status":"open","note":"b"}]}`,
		`{"rechecks":[{"id":"f1","status":"resolved","evidence":{"path":"x.go","line":1}},{"id":"f1","status":"resolved","evidence":{"path":"x.go","line":2}}]}`,
	} {
		input := recheckOnlyInput(t)
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", reply)}}
		result, err := Run(t.Context(), Options{TargetOnly: true, Input: input, Model: "fake", Client: client})
		if !errors.Is(err, errIncompleteRecheck) || len(result.Rechecks) != 0 || result.Coverage.RunFailure == nil ||
			result.Coverage.RunFailure.Classification != store.FailureFormat || len(result.Failures) != 1 {
			t.Fatalf("reply=%s err=%v rechecks=%+v coverage=%+v", reply, err, result.Rechecks, result.Coverage)
		}
	}
}

func TestProviderDeadlineRetainsRecheckProgress(t *testing.T) {
	for _, cause := range []error{
		&llm.TransportError{Err: context.DeadlineExceeded},
		&llm.StreamClosedError{Err: context.DeadlineExceeded},
		&llm.StreamIdleError{},
	} {
		cp := newCheckpointCoordinator(NewCheckpointStore(t.TempDir()), strings.Repeat("e", 64), "fake", false)
		cp.cp.InProgressAgents = map[string]agent.TurnCheckpoint{"recheck": {CompletedTurns: 3}}
		stats := agent.Stats{StopReason: agent.StopReasonDeadline}
		resetFailedRecheck(cp, cause, stats)
		if cp.cp.InProgressAgents["recheck"].CompletedTurns != 3 {
			t.Fatalf("lost resumable provider interruption %v", cause)
		}
		// A checkpoint writer can retain the last clean tool turn instead
		// of persisting the forced wrap-up that hit the provider error.
		stats.LimitReminderFired = true
		resetFailedRecheck(cp, cause, stats)
		if cp.cp.InProgressAgents["recheck"].CompletedTurns != 3 {
			t.Fatalf("cleared a clean turn preceding the failed wrap-up: %v", cause)
		}
		resetFailedRecheck(cp, errTruncatedRecheck, stats)
		if _, ok := cp.cp.InProgressAgents["recheck"]; ok {
			t.Fatal("retained exhausted recheck")
		}
	}
}

func TestUpstreamRecheckFailureSurvivesLastEndpoint(t *testing.T) {
	for _, cause := range []error{
		&llm.HTTPError{StatusCode: 400},
		&llm.StreamError{Type: "invalid_request_error", Summary: "rejected"},
		&llm.StreamProtocolError{Err: errors.New("invalid recheck stream")},
		&llm.RequestError{Err: errors.New("redirect blocked")},
		&llm.StreamIdleError{},
		&llm.StreamBreakerError{Drops: 3},
		&llm.TransportError{Err: context.DeadlineExceeded},
		&llm.StreamClosedError{Err: context.DeadlineExceeded},
	} {
		res, err := Run(context.Background(), Options{Input: recheckOnlyInput(t), Client: &errorStreamer{err: cause}, Model: "fake"})
		if !errors.Is(err, cause) || len(res.Failures) != 1 || !res.Coverage.IsIncomplete() {
			t.Fatalf("cause=%v error=%v failures=%v coverage=%+v", cause, err, res.Failures, res.Coverage)
		}
	}
}

func TestRecheckAfterLimitedProviderFailure(t *testing.T) {
	for _, mode := range []string{"provider failure", "restart before cleanup"} {
		t.Run(mode, func(t *testing.T) {
			checkpoints := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("d", 64)
			expired := agent.TurnCheckpoint{
				Model: "fake", CompletedTurns: 3, StopReason: agent.StopReasonDeadline,
				LimitReminderFired: true, LimitReminderActive: true, LimitReminderUsed: true,
				Messages: []llm.Message{llm.TextMessage("user", "recheck")},
			}
			if err := checkpoints.Save(&Checkpoint{Version: checkpointFormatVersion, Key: key,
				InProgressAgents: map[string]agent.TurnCheckpoint{"recheck": expired}}); err != nil {
				t.Fatal(err)
			}
			if mode == "provider failure" {
				cp := newCheckpointCoordinator(checkpoints, key, "fake", false)
				resetFailedRecheck(cp, &llm.StreamIdleError{}, agent.Stats{StopReason: agent.StopReasonDeadline, LimitReminderFired: true})
				if _, ok := cp.cp.InProgressAgents["recheck"]; ok {
					t.Fatal("kept a forced wrap-up after an upstream interruption")
				}
			}
			restarted := newCheckpointCoordinator(checkpoints, key, "fake", false)
			client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[{"id":"f1","status":"open"}]}`)}}
			opts := Options{Input: recheckOnlyInput(t), Client: client, Model: "fake"}
			out := runRecheckWithCheckpoint(t.Context(), opts, CommonPrompts{}, nil, nil, restarted, nil, func(string, llm.Usage) {}, nil)
			if out.err != nil || len(out.rechecks) != 1 || out.rechecks[0].ExecutionFailed || out.rechecks[0].Status != finding.RecheckOpen ||
				len(client.requests) != 1 || client.requests[0].ToolChoice == llm.ToolChoiceNone || isTruncatedStop(out.report.Stats) {
				t.Fatalf("retry inherited the expired wrap-up: %+v, err=%v", out.report, out.err)
			}
		})
	}
}

func TestMixedDirectionStreamFailuresAllowFailoverInEitherOrder(t *testing.T) {
	rejected := &llm.StreamError{Type: "invalid_request_error", Summary: "bad request"}
	unavailable := &llm.StreamError{Type: "server_error", Summary: "server failure"}
	for _, pair := range [][2]*llm.StreamError{{rejected, unavailable}, {unavailable, rejected}} {
		t.Run(pair[0].Type+" first", func(t *testing.T) {
			input := surveyTestInput(t)
			synctest.Test(t, func(t *testing.T) {
				client := &scriptedStreamer{fn: func(_ context.Context, req llm.Request) ([]llm.Event, error) {
					task := lastText(req)
					switch {
					case strings.Contains(task, "plan the review"):
						return terminalEvents("", directionsJSON(3)), nil
					case strings.Contains(task, "review direction 1"):
						return terminalEvents("", `{"findings":[]}`), nil
					case strings.Contains(task, "review direction 2"):
						return nil, pair[0]
					case strings.Contains(task, "review direction 3"):
						return nil, pair[1]
					default:
						return terminalEvents("", "Survey facts."), nil
					}
				}}
				res, err := Run(t.Context(), Options{Input: input, Client: client, Model: "home", Plan: "survey", FailoverIncomplete: true})
				var incomplete *IncompleteRetryableError
				if !errors.As(err, &incomplete) || !llm.IsFailoverEligibleError(err) || len(incomplete.FailedAgents) != 2 ||
					res.Coverage == nil || res.Coverage.CompletedDirections != 1 || res.Coverage.FailedDirections != 2 {
					t.Fatalf("mixed failure: %v, coverage=%+v", err, res.Coverage)
				}
				home := EndpointFailures(err, "home")["home"]
				if !errors.Is(home, rejected) || !errors.Is(home, unavailable) {
					t.Fatalf("lost endpoint causes: %v", home)
				}
			})
		})
	}
}

func TestFailoverEndpointsKeepOnlyProviderFailuresAndLimits(t *testing.T) {
	rejection := &llm.HTTPError{StatusCode: 401}
	limit := &llm.HTTPError{StatusCode: 429}
	for _, task := range []error{errIncompleteRecheck, errTruncatedRecheck, errors.New("reviewer reached turn limit")} {
		spill := &EndpointError{Endpoint: "backup", Err: rejection}
		for _, cause := range []error{errors.Join(task, spill), errors.Join(spill, task)} {
			err := &IncompleteRetryableError{Cause: cause}
			res := Result{Model: "home"}
			if got := res.FailoverEndpoints(err); len(got) != 1 || !errors.Is(got["backup"], rejection) || !errors.Is(err, task) {
				t.Fatalf("failover=%v, original=%v", got, err)
			}
			res.Agents = []AgentReport{{Name: "recheck", limit: limit}}
			if got := res.FailoverEndpoints(err); len(got) != 2 || !errors.Is(got["home"], limit) {
				t.Fatalf("lost explicit home limit: %v", got)
			}
		}
	}
}

func TestRecheckCheckpointOwnership(t *testing.T) {
	for _, mode := range []string{"gate", "pool", "other endpoint", "resumed"} {
		t.Run(mode, func(t *testing.T) {
			checkpoints := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("e", 64)
			turn := agent.TurnCheckpoint{Model: "home", CompletedTurns: 3, Messages: []llm.Message{llm.TextMessage("user", "evidence")}}
			if err := checkpoints.Save(&Checkpoint{Version: checkpointFormatVersion, Key: key, InProgressAgents: map[string]agent.TurnCheckpoint{"recheck": turn}}); err != nil {
				t.Fatal(err)
			}
			opts := Options{Input: recheckOnlyInput(t), Model: "home", Client: &errorStreamer{err: agent.ErrTurnLimit}}
			if mode == "other endpoint" {
				opts.EndpointModel = "backup"
			}
			cp := newCheckpointCoordinator(checkpoints, key, opts.checkpointEndpoint(), false)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				var gate *launchGate
				switch mode {
				case "gate":
					gate = newLaunchGateWithTimeout(0)
					release, err := gate.Acquire(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				case "pool":
					opts.Pool = NewWorkerPool(1)
					release := opts.Pool.TryAcquire("home")
					defer release()
				}
				done := make(chan recheckOutcome, 1)
				go func() {
					done <- runRecheckWithCheckpoint(ctx, opts, CommonPrompts{}, nil, nil, cp, gate, func(string, llm.Usage) {}, nil)
				}()
				want := agent.ErrTurnLimit
				if mode == "gate" || mode == "pool" {
					synctest.Wait()
					cancel(ErrReviewTimeout)
					want = ErrReviewTimeout
				}
				if out := <-done; !errors.Is(out.err, want) {
					t.Fatalf("got %v, want %v", out.err, want)
				}
			})
			saved, err := checkpoints.Load(key)
			if err != nil || saved == nil {
				t.Fatal("missing checkpoint", err)
			}
			got, exists := saved.InProgressAgents["recheck"]
			if mode == "resumed" {
				if exists {
					t.Fatal("exhausted resumed turn not cleared")
				}
			} else if !exists || !reflect.DeepEqual(got, turn) {
				t.Fatalf("lost prior evidence: %+v", got)
			}
		})
	}
}

func TestRecheckTurnLimitDuringCoverageRepairRetries(t *testing.T) {
	in := recheckOnlyInput(t)
	in.Prior = append(in.Prior, source.PriorFinding{Finding: findingForTest("f2")})
	// Exhaust 58 tool turns, then return incomplete rechecks on turns 59 and 60
	// so turn 61 fails with agent.ErrTurnLimit during coverage repair.
	responses := make([][]llm.Event, 0, 60)
	for i := 0; i < 58; i++ {
		responses = append(responses, wrapUpRead("r", llm.Usage{}))
	}
	responses = append(responses,
		terminalEvents("", `{"rechecks":[{"id":"f1","status":"open"}]}`),
		terminalEvents("", `{"rechecks":[{"id":"f1","status":"open"}]}`),
	)
	client := &sequenceStreamer{responses: responses}
	res, err := Run(t.Context(), Options{
		Input:           in,
		Client:          client,
		Model:           "fake",
		Language:        "en",
		RetryIncomplete: true,
	})
	var inc *IncompleteRetryableError
	if !errors.As(err, &inc) || !slices.Equal(inc.FailedAgents, []string{"recheck"}) || !errors.Is(err, agent.ErrTurnLimit) {
		t.Fatalf("turn-limit coverage repair not retryable: err=%v rechecks=%+v coverage=%+v", err, res.Rechecks, res.Coverage)
	}
	if len(res.Failures) != 1 || res.Coverage == nil || res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureTurnLimit {
		t.Fatalf("unexpected coverage failure: failures=%+v coverage=%+v", res.Failures, res.Coverage)
	}
}
