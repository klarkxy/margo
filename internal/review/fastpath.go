package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/structured"
)

const singlePassDirectionName = "Full Change Review"

const singlePassFindingsFormat = `{
  "findings": [
    {
      "kind": "bug | security | investigate",
      "severity": "critical | error | warning | info",
      "path": "path/to/file",
      "start_line": 1,
      "end_line": 1,
      "existing_code": "optional verbatim head-side code line(s) at start_line..end_line",
      "title": "...",
      "scenario": "...",
      "evidence": [
        { "path": "path/to/file", "start_line": 1, "end_line": 1, "note": "..." }
      ],
      "example": "..."
    }
  ],
  "assessment": {
    "verdict": "approved | needs-decision | changes-requested",
    "summary": "- ...\n- ...",
    "direction": ""
  }
}`

const reasoningFirstSinglePassFormat = `{
  "findings": [
    {
      "path": "path/to/file",
      "start_line": 1,
      "end_line": 1,
      "existing_code": "optional verbatim head-side code line(s) at start_line..end_line",
      "title": "...",
      "scenario": "...",
      "evidence": [
        { "path": "path/to/file", "start_line": 1, "end_line": 1, "note": "..." }
      ],
      "example": "...",
      "kind": "bug | security | investigate",
      "severity": "critical | error | warning | info"
    }
  ],
  "assessment": {
    "summary": "- ...\n- ...",
    "direction": "",
    "verdict": "approved | needs-decision | changes-requested"
  }
}`

var errSinglePassDecisionBasis = errors.New("re-read the earlier ## Diff section. For needs-decision, supply a top-level decision_basis with the exact path and head_start from a relevant @@ head header. Ask about changed behavior, not how to conduct the review")

func singlePassDirection() Direction {
	return Direction{
		Name:      singlePassDirectionName,
		Focus:     "Review all modified files, edge cases, and interactions introduced by this change.",
		Questions: []string{"Are there any correctness, concurrency, resource-lifecycle, or security bugs in the changed code?"},
	}
}

// eligibleForSinglePassConfig checks model-independent criteria for the
// small-PR single-pass fast path. Keeping checkpoint fingerprinting scoped to
// these checks prevents cross-context-window failover from changing input keys.
func eligibleForSinglePassConfig(opts Options, reviewed []*diff.File) bool {
	if !opts.SmallPRFastPath || opts.TargetOnly || opts.Input == nil || len(reviewed) == 0 {
		return false
	}
	if opts.effectiveScaleBudget().Tier != "small" {
		return false
	}
	if len(opts.Input.Prior) > 0 || opts.RefreshPrior != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(opts.Intensity), store.IntensityHeavy) {
		return false
	}
	if opts.SurveyTurns != (store.TurnLimits{}) {
		return false
	}
	if hasTruncatedRequirementDiscussion(opts.Input.PR) {
		return false
	}
	return true
}

func eligibleForSinglePassFastPath(opts Options, common CommonPrompts, reviewed []*diff.File, cp *checkpointCoordinator) bool {
	if !eligibleForSinglePassConfig(opts, reviewed) {
		return false
	}
	if !common.FullDiff || len(common.FoldedFiles) > 0 {
		return false
	}
	if hasTruncatedRenderedRequirementDiscussion(opts.Input.PR, common) {
		return false
	}
	if cp != nil && cp.hasMultiStageState() {
		return false
	}
	return true
}

func hasTruncatedRequirementDiscussion(pr *source.PRRef) bool {
	if pr == nil {
		return false
	}
	for _, item := range pr.Issues {
		if !item.IsRequirement() {
			continue
		}
		if item.ReadError != "" || item.DiscussionError != "" {
			return true
		}
		if item.CommentCount < 0 || item.CommentCount > len(item.Comments) {
			return true
		}
	}
	return false
}

func hasTruncatedRenderedRequirementDiscussion(pr *source.PRRef, common CommonPrompts) bool {
	if pr == nil || common.Change == "" {
		return false
	}
	hasReq := false
	for _, item := range pr.Issues {
		if item.IsRequirement() {
			hasReq = true
			break
		}
	}
	if !hasReq {
		return false
	}
	for _, marker := range []string{
		"[comment truncated]",
		"[discussion truncated",
		"[issue truncated]",
		"[issue bodies truncated",
		"[directory truncated]",
		"[discussion not loaded]",
	} {
		if strings.Contains(common.Change, marker) {
			return true
		}
	}
	return false
}

func singlePassSchemaFor(reasoningFirst bool) json.RawMessage {
	findingsJSON := findingsItemsJSON
	assessmentJSON := assessmentPropertyJSON
	if reasoningFirst {
		findingsJSON = reasoningFirstFindingsItemsJSON
		assessmentJSON = reasoningFirstAssessmentPropertyJSON
	}
	return json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": %s,
    "assessment": %s
  }
}`, findingsJSON, assessmentJSON))
}

func singlePassTask(common CommonPrompts, opts Options, snap *checklistSnapshot, turns store.ReviewerTurns) string {
	turns = turns.Resolved()
	scale, _ := changeScale(opts.Input)
	hints := common.changeHintsFor(opts.Input)
	var checklists string
	if opts.Input != nil && snap != nil {
		checklists = snap.RenderReviewSection(reviewedPaths(opts.Input))
	}
	format := singlePassFindingsFormat
	if opts.Experiments.ReasoningFirst {
		format = reasoningFirstSinglePassFormat
	}
	return collapseBlankLines(render(template("task-fastpath.md"), map[string]string{
		"CHANGE_SCALE":                scale,
		"CHANGE_HINTS":                hints,
		"CHECKLISTS_SECTION":          checklists,
		"DIRECTION_FIRST_REMINDER":    fmt.Sprint(turns.FirstReminder),
		"DIRECTION_REMINDER_INTERVAL": fmt.Sprint(turns.Interval),
		"ASSESSMENT_INSTRUCTIONS":     assessmentInstructions(opts.Language),
		"SINGLE_PASS_FORMAT":          format,
		"LANGUAGE":                    languageName(opts.Language),
	}))
}

func decodeSinglePassOutput(raw json.RawMessage) ([]finding.Candidate, *finding.Assessment, error) {
	candidates, err := finding.DecodeFindings(raw)
	if err != nil {
		return nil, nil, err
	}
	var payload struct {
		Assessment *finding.Assessment `json:"assessment,omitempty"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, err
	}
	return candidates, finding.NormalizeAssessment(payload.Assessment), nil
}

func normalizeSinglePassReply(raw json.RawMessage) (json.RawMessage, []string) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return raw, nil
	}
	var changes []string
	assessment, _ := obj["assessment"].(map[string]any)
	for _, field := range []string{"summary", "direction"} {
		items, ok := assessment[field].([]any)
		if !ok || len(items) == 0 {
			continue
		}
		lines := make([]string, 0, len(items))
		for _, item := range items {
			line, ok := item.(string)
			if !ok || strings.TrimSpace(line) == "" {
				return raw, nil
			}
			lines = append(lines, line)
		}
		assessment[field] = strings.Join(lines, "\n")
		changes = append(changes, field)
	}
	if len(changes) == 0 {
		return raw, nil
	}
	result, err := json.Marshal(obj)
	if err != nil {
		return raw, nil
	}
	return result, changes
}

func singlePassValidator(reasoningFirst bool, reviewed []*diff.File, logger agent.Logger) func(string) (json.RawMessage, error) {
	schema := singlePassSchemaFor(reasoningFirst)
	parse := jsonFinish(schema, logger)
	decisionPending := false
	return func(text string) (json.RawMessage, error) {
		raw, err := parse(text)
		if err != nil && len(raw) > 0 {
			if normalized, changes := normalizeSinglePassReply(raw); len(changes) > 0 {
				raw = normalized
				err = structured.Validate(raw, schema)
			}
		}
		if err != nil {
			return raw, err
		}
		_, assessment, err := decodeSinglePassOutput(raw)
		if err != nil {
			return raw, err
		}
		if (decisionPending && assessment == nil) || (assessment != nil && assessment.Verdict == finding.AssessmentNeedsDecision && !validDecisionBasis(raw, reviewed)) {
			decisionPending = true
			return raw, errSinglePassDecisionBasis
		}
		return raw, nil
	}
}

func runSinglePassReview(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	reviewed []*diff.File,
	toolset []agent.Tool,
	artifacts *Artifacts,
	cp *checkpointCoordinator,
	addUsage func(string, llm.Usage),
	progress func(string),
) (reviewerOutcome, []Failure, []AgentReport, func(Endpoint) []llm.Message, error) {
	const (
		k        = 1
		name     = "reviewer-d1"
		cpKey    = "d:1"
		dirLabel = "1. " + singlePassDirectionName
	)
	opts.Pool = effectivePool(opts)
	outcome := reviewerOutcome{
		agentName: name,
		group:     k,
		direction: dirLabel,
	}
	if saved, ok := cp.reviewerState(cpKey); ok && !isTruncatedStop(saved.Report.Stats) {
		outcome.candidates = saved.Candidates
		outcome.assessment = saved.Assessment
		outcome.stats = saved.Report.Stats
		outcome.reused = true
		opts.Live.finishDirection(opts.AttemptID, &outcome)
		progress("directions 1/1")
		return outcome, nil, []AgentReport{saved.Report}, nil, nil
	}

	progress("directions 0/1")
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	scaleBudget := opts.effectiveScaleBudget()
	turns := opts.ReviewerTurns.Resolved()
	wrapUpCfg := peerWrapUpConfig{
		Total:                 1,
		DirectionOutputBudget: scaleBudget.DirectionOutputBudget(),
	}
	if opts.budgetTracker != nil && scaleBudget.SoftOutputTokenLimit > 0 {
		wrapUpCfg.SoftOutputTokenBudget = scaleBudget.SoftOutputTokenLimit
		wrapUpCfg.OutputTokens = opts.budgetTracker.OutputTokens
	}
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && opts.Timeout > 0 {
		wrapUpCfg.RemainingTime = budget.remaining
	}
	wrapUp := newPeerWrapUpCoordinator(ctx, wrapUpCfg)
	if wrapUp != nil && opts.budgetTracker != nil {
		opts.budgetTracker.OnUpdate(wrapUp.NotifyBudget)
	}
	defer wrapUp.Close()

	obs := opts.metrics.AgentObserver(AgentMeta{
		Name:        name,
		Kind:        "reviewer",
		DirectionID: cpKey,
	})
	report := AgentReport{Name: name, Kind: "reviewer", Group: k, Direction: dirLabel}
	fail := func(err error) (reviewerOutcome, []Failure, []AgentReport, func(Endpoint) []llm.Message, error) {
		err = timeoutError(ctx, err, opts.Timeout)
		report.fail(err)
		outcome.err = err
		opts.Live.finishDirection(opts.AttemptID, &outcome)
		failures := []Failure{{Agent: name, Group: k, Direction: dirLabel, Error: report.Error}}
		return outcome, failures, []AgentReport{report}, nil, &everyReviewerFailedError{cause: err}
	}

	logger, err := artifacts.Logger(name)
	if err != nil {
		return fail(err)
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, name, "reviewer", dirLabel, opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(outcome.liveError()) }()

	searchCheckpointAfter := 0
	if opts.Experiments.SearchCheckpointRounds > 0 && len(reviewed) > 1 {
		searchCheckpointAfter = opts.Experiments.SearchCheckpointRounds
	}
	onLiveEvent := wrapUp.observe(0, wrapLiveEventWithBudget(liveWorker.OnAgentEvent, opts.budgetTracker))
	wrapUpEntered := false
	defer func() {
		if wrapUpEntered {
			wrapUp.MarkFinished(0)
		}
	}()

	taskText := singlePassTask(common, opts, snap, turns)
	var retryErr error
	streamBreakerRetry := false
	var retryProgress workerRetryProgress

	for attempt := 0; ; attempt++ {
		if trippedErr := opts.passTracker.trippedError(opts.checkpointEndpoint()); trippedErr != nil {
			if retryErr != nil {
				return fail(fmt.Errorf("direction %d: %w", k, retryErr))
			}
			return fail(fmt.Errorf("direction %d: %w", k, trippedErr))
		}
		var timing workerTurnTiming
		var tripped bool
		slot, found, assessment, res, retrySpill, handled, attemptErr := func() (selected agentSlot, candidates []finding.Candidate, assessed *finding.Assessment, result agent.Result, spillAgain, done bool, attemptFailure error) {
			slotStart := time.Now()
			slot, err := acquireAgentSlot(ctx, opts, cp, name, priorityCritical, true)
			obs.RecordQueueWait(time.Since(slotStart))
			if err != nil {
				return agentSlot{}, nil, nil, agent.Result{}, false, true, fmt.Errorf("direction %d: %w", k, err)
			}
			defer slot.release()
			defer func() {
				if done || spillAgain {
					return
				}
				if attemptFailure == nil {
					opts.passTracker.recordSuccess(selected.Name)
				} else {
					tripped = opts.passTracker.recordFailure(selected.Name, name, attemptFailure)
				}
			}()
			if trippedErr := opts.passTracker.trippedError(slot.Name); trippedErr != nil {
				if slot.spilled && !opts.passTracker.isTripped(opts.checkpointEndpoint()) {
					return agentSlot{}, nil, nil, agent.Result{}, true, false, nil
				}
				if retryErr != nil {
					report.Model = ""
					var epErr *EndpointError
					if errors.As(retryErr, &epErr) {
						report.Model = epErr.Endpoint
					}
					return agentSlot{}, nil, nil, agent.Result{}, false, true, fmt.Errorf("direction %d: %w", k, retryErr)
				}
				report.Model = ""
				slot.report(&report)
				return agentSlot{}, nil, nil, agent.Result{}, false, true, fmt.Errorf("direction %d: %w", k, slot.wrap(trippedErr))
			}
			if retryErr != nil && !workerRetryFits(ctx, 0) {
				return agentSlot{}, nil, nil, agent.Result{}, false, true, fmt.Errorf("direction %d: %w", k, retryErr)
			}
			wrapUpEntered = true
			slotName := slot.Name
			liveWorker.SlotAcquired(slot.Name, slot.spilled)
			report.Model = ""
			slot.report(&report)
			effort := opts.stageEffort(slot.Effort, stageReviewer)
			if streamBreakerRetry && !agent.EffortScopedCache(slot.Client, slot.Model) {
				effort = capWorkerRetryEffort(effort)
			}
			obs.SetModel(slotMetricsModel(slot), effort, slot.spilled)

			cfg := agent.RunConfig{
				Model:                 slot.Model,
				CheckpointModel:       slot.Name,
				Effort:                effort,
				SessionID:             opts.sessionID,
				System:                common.System,
				Tools:                 toolset,
				Finish:                singlePassValidator(opts.Experiments.ReasoningFirst, reviewed, logger),
				MaxTurns:              agent.UnlimitedTurns,
				TurnReminder:          reviewerReminder(turns),
				ContextWindow:         slot.ContextWindow,
				ToolOutputCap:         reviewToolOutputCap,
				TurnOutputCap:         reviewTurnOutputCap,
				SearchCheckpointAfter: searchCheckpointAfter,
				WrapUpSignal:          wrapUp.Signal(0),
				OnStart: func(cp *agent.TurnCheckpoint) {
					retryProgress.seed(cp)
					wrapUp.start(0, cp)
				},
				IdleTimeout: slot.IdleTimeout,
				TurnTimeout: opts.TurnTimeout,
				CanFailover: opts.canFailover,
				Logger:      logger,
				Observer:    agentObserverInterface(obs),
				OnLiveEvent: timing.observe(func(ev agent.LiveEvent) {
					if ev.Kind == agent.LiveEventTurnDone {
						opts.passTracker.recordSuccess(slotName)
					}
					onLiveEvent(ev)
				}),
				OnToolResults: func([]llm.Message, []*llm.ToolUse, []llm.Part) {
					timing.markToolRound(&retryProgress)
					wrapUp.afterTools(0, timing.slowest)
				},
			}
			// Preserve byte-identical L0 + L1 + L2 prompt-cache prefixes.
			initial := initialParts(common, taskText)
			if err := opts.fitRestoredWorker(&cfg, initial); err != nil {
				return slot, nil, nil, agent.Result{}, false, false, err
			}
			activeStart := time.Now()
			res, err := cp.runAgent(ctx, name, slot.Client, cfg, initial, nil)
			activeEnd := time.Now()
			obs.AddTiming(activeStart, activeEnd)
			outcome.duration += activeEnd.Sub(activeStart)
			report.Stats = res.Stats
			outcome.stats = res.Stats
			outcome.usage.Add(res.Usage)
			addUsage(name, res.Usage)
			if err != nil {
				return slot, nil, nil, res, false, false, err
			}
			found, assessed, err := decodeSinglePassOutput(res.Raw)
			if err != nil {
				return slot, nil, nil, res, false, false, fmt.Errorf("returned invalid findings JSON: %w", err)
			}
			return slot, found, assessed, res, false, false, nil
		}()
		if handled {
			return fail(attemptErr)
		}
		if retrySpill {
			attempt--
			continue
		}
		if attemptErr == nil {
			for j := range found {
				found[j].Group = k
			}
			report.Findings = len(found)
			outcome.candidates = found
			outcome.assessment = assessment
			if !isTruncatedStop(res.Stats) {
				cp.recordReviewerDoneWithAssessment(cpKey, name, found, assessment, report)
			}
			opts.Live.finishDirection(opts.AttemptID, &outcome)
			if outcome.complete() {
				progress("directions 1/1")
			}
			var historyFor func(Endpoint) []llm.Message
			if !slot.spilled && len(res.Messages) > 0 {
				cached := markLastPartCache(res.Messages)
				home := opts.checkpointEndpoint()
				historyFor = func(ep Endpoint) []llm.Message {
					if ep.Name == home {
						return cached
					}
					return nil
				}
			}
			return outcome, nil, []AgentReport{report}, historyFor, nil
		}

		delay, retry := shouldRetryWorkerInPass(ctx, opts, slot, attemptErr, res.Stats, attempt+1)
		stoppedByProgress := retryProgress.recordAttempt(attemptErr, timing.advanced)
		retryErr = slot.wrap(attemptErr)
		// Single-pass is the sole entry stage (no completed siblings to preserve).
		// When the endpoint fails cold on attempt 0 before completing any turn,
		// hand off immediately to runner failover / engine circuit breakers instead
		// of burning in-pass backoff retries. Once any turn has completed, preserve
		// full in-pass retry recovery.
		coldEndpointFailure := attempt == 0 && !timing.progressed && retryProgress.maxCompletedTurn == 0 && isTransientEndpointFailure(attemptErr)
		if tripped || !retry || coldEndpointFailure || stoppedByProgress || timing.stalled(attemptErr, slot.IdleTimeout) {
			return fail(fmt.Errorf("direction %d: %w", k, retryErr))
		}
		wrapUp.pauseForRetry(0)
		if isStreamBreakerRetry(attemptErr) {
			streamBreakerRetry = true
		}
		if logger != nil {
			logger.Log("worker_retry", map[string]any{
				"attempt":           attempt + 1,
				"max_retries":       opts.WorkerRetries,
				"delay_ms":          delay.Milliseconds(),
				"model":             slot.Name,
				"effort_stepped_dn": streamBreakerRetry && !agent.EffortScopedCache(slot.Client, slot.Model),
				"error":             llm.SanitizeErrorText(attemptErr.Error()),
			})
		}
		liveWorker.Retrying(attempt+1, opts.WorkerRetries, delay, attemptErr)
		if waitErr, aborted := waitWorkerRetryOrAbort(ctx, delay, opts.passTracker.trippedCh(slot.Name)); waitErr != nil || aborted {
			if waitErr != nil {
				return fail(fmt.Errorf("direction %d: %w", k, waitErr))
			}
			return fail(fmt.Errorf("direction %d: %w", k, retryErr))
		}
		liveWorker.Requeued(attempt+1, opts.WorkerRetries, opts.checkpointEndpoint())
	}
}
