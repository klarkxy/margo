package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/readlimit"
	"github.com/klarkxy/margo/internal/structured"
)

type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (string, error)
}

type Streamer interface {
	Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error]
}

// EffortScopedCache reports whether this provider partitions cache entries
// by reasoning effort. Other streamers keep the ordinary stage policy.
func EffortScopedCache(client Streamer, model string) bool {
	c, ok := client.(interface{ EffortScopedCache(string) bool })
	return ok && c.EffortScopedCache(model)
}

type RunConfig struct {
	Model                     string
	CheckpointModel           string
	Effort                    string
	SessionID                 string
	System                    string
	Tools                     []Tool
	ToolChoice                string
	Finish                    func(text string) (json.RawMessage, error)
	RetryFinish               func(json.RawMessage) error
	TextCompletion            *TextCompletion
	MaxTurns                  int
	MaxTokens                 int
	ContextWindow             int
	ToolOutputCap             int
	SearchCheckpointAfter     int
	SearchCheckpointText      string
	WrapUpSignal              <-chan WrapUpHint
	IdleTimeout               time.Duration
	CanFailover               func() bool // Recheck availability before cutting short a slow retry.
	MaxConsecutiveStreamDrops int
	RemainingTime             func() (remaining time.Duration, total time.Duration, ok bool)
	History                   []llm.Message
	Resume                    *TurnCheckpoint
	OnStart                   func(*TurnCheckpoint) // Validated, read-only checkpoint or nil for a fresh start.
	OnCheckpoint              func(TurnCheckpoint)
	Logger                    Logger
	Observer                  Observer
	OnFirstResponse           func()
	OnReadPage                func(ReadPage)
	OnLiveEvent               func(LiveEvent)
}

// WrapUpHint is a soft request to finish. It never disables tools or
// marks a valid final answer as truncated.
type WrapUpHint struct {
	Cause string
	Text  string
}

const (
	maxFormatRetries                 = 2
	defaultMaxConsecutiveStreamDrops = 3
)

type Logger interface {
	Log(kind string, value any)
}

// StopReason identifies which budget or loop limit forced the agent to wrap up.
type StopReason string

const (
	StopReasonNone          StopReason = ""
	StopReasonTurns         StopReason = "turns"
	StopReasonTokens        StopReason = "tokens"
	StopReasonContextWindow StopReason = "context_window"
	StopReasonDeadline      StopReason = "deadline"
)

// Description returns a short human-readable label for a StopReason.
func (r StopReason) Description() string {
	switch r {
	case StopReasonTurns:
		return "turn limit"
	case StopReasonTokens:
		return "token budget"
	case StopReasonContextWindow:
		return "context window limit"
	case StopReasonDeadline:
		return "time deadline"
	default:
		return string(r)
	}
}

// ErrTurnLimit means no further turn is allowed, even for a final reply.
var ErrTurnLimit = errors.New("agent reached turn limit without a final reply")

// DisabledToolsError reports repeated tool requests after tools were disabled.
// A hard wrap-up has a limit to report. Format repair alone does not.
type DisabledToolsError struct {
	Reason StopReason
}

func (e *DisabledToolsError) Error() string {
	const message = "model repeatedly requested disabled tools"
	if e.Reason == StopReasonNone {
		return "final reply unusable: " + message
	}
	return message + " during wrap-up (" + e.Reason.Description() + ")"
}

type Stats struct {
	Turns                 int            `json:"turns"`
	ToolCalls             map[string]int `json:"tool_calls"`
	LimitReminderFired    bool           `json:"limit_reminder_fired"`
	StopReason            StopReason     `json:"stop_reason,omitempty"`
	FormatRetries         int            `json:"format_retries"`
	StreamDrops           int            `json:"stream_drops,omitempty"`
	SearchCheckpointFired bool           `json:"search_checkpoint_fired,omitempty"`
	Failed                bool           `json:"failed"`
}

type Result struct {
	Text     string
	Raw      json.RawMessage
	Usage    llm.Usage
	Messages []llm.Message
	Stats    Stats
}

func (cfg RunConfig) checkpointIdentity() string {
	if strings.TrimSpace(cfg.CheckpointModel) != "" {
		return strings.TrimSpace(cfg.CheckpointModel)
	}
	return strings.TrimSpace(cfg.Model)
}

func Run(ctx context.Context, client Streamer, cfg RunConfig, initial []llm.Part) (res Result, runErr error) {
	if cfg.MaxTurns == 0 {
		cfg.MaxTurns = 40
	}
	if cfg.ToolOutputCap == 0 {
		cfg.ToolOutputCap = ModelOutputCap
	}
	start := time.Now()
	deadline, hasDeadline := ctx.Deadline()
	totalTime := time.Duration(0)
	if hasDeadline {
		totalTime = deadline.Sub(start)
	}
	baseHistoryLen := len(cfg.History)
	cpModel := cfg.checkpointIdentity()

	var messages []llm.Message
	var reads contextReads
	var deltaUsage llm.Usage
	var priorUsage llm.Usage
	stats := Stats{ToolCalls: map[string]int{}}
	streaks := newToolFailureStreak(nil)
	limitReminderUsed := false
	limitReminderActive := false
	contextFuseActive := false
	disabledToolTurns := 0
	var wrapUpCauses []string
	progress := retryProgress{publish: cfg.OnCheckpoint}
	priorSearchRounds := 0
	priorSearchFired := false
	startTurn := 1

	degradedEffortCap := ""
	flash := &progress.flash

	// A fallback's limits do not apply to another endpoint's history.
	if cfg.Resume.ValidFor(cpModel, baseHistoryLen) {
		// Restarting an exhausted worker requires a fresh task. A caller
		// supplying only the saved turn cannot reset its token allowance.
		if len(initial) == 0 && cfg.MaxTokens > 0 && cfg.Resume.PriorUsage.Total() >= cfg.MaxTokens {
			if cfg.OnStart != nil {
				cfg.OnStart(nil)
			}
			stats.StopReason = StopReasonTokens
			return Result{Stats: stats}, errTokenLimit
		}
		cfg.Resume = cfg.Resume.ForRetry(cfg.MaxTurns, cfg.MaxTokens)
	} else {
		cfg.Resume = nil
	}
	if cfg.CheckpointFits(cfg.Resume) {
		messages = CloneMessagesWithCacheMarks(cfg.Resume.Messages, cfg.Resume.CacheMarks)
		progress.last = cfg.Resume
		progress.budgetOutput = cfg.Resume.PriorBudgetOutput()
		priorUsage = cfg.Resume.PriorUsage
		wrapUpCauses = slices.Clone(cfg.Resume.WrapUpCauses)
		disabledToolTurns = cfg.Resume.DisabledToolTurns
		stats.Turns = cfg.Resume.CompletedTurns
		for k, v := range cfg.Resume.ToolCalls {
			stats.ToolCalls[k] = v
		}
		stats.SearchCheckpointFired = cfg.Resume.SearchCheckpointFired
		stats.StreamDrops = cfg.Resume.StreamDrops
		streaks = newToolFailureStreak(cfg.Resume.ToolFailureStreaks)
		priorSearchRounds = cfg.Resume.SearchCheckpointRounds
		priorSearchFired = cfg.Resume.SearchCheckpointFired
		degradedEffortCap = cfg.Resume.DegradedEffortCap
		flash.used = cfg.Resume.FlashRecoveryUsed
		flash.repairInput = cfg.Resume.RepairPromptTokens
		startTurn = cfg.Resume.CompletedTurns + 1
	} else {
		messages = append([]llm.Message(nil), cfg.History...)
		if len(initial) > 0 {
			messages = append(messages, llm.Message{Role: "user", Parts: append([]llm.Part(nil), initial...)})
		}
	}

	if cfg.OnStart != nil {
		cfg.OnStart(progress.last)
	}
	logged := len(messages)
	frozenEnd := frozenPrefixLen(baseHistoryLen, len(initial), messages)
	searchCheckpoint := newSearchCheckpointTracker(cfg.SearchCheckpointAfter, cfg.SearchCheckpointText, priorSearchRounds, priorSearchFired)

	cumulativeUsage := func() llm.Usage {
		u := priorUsage
		u.Add(deltaUsage)
		return u
	}
	defer func() {
		res.Usage = deltaUsage
		// Charge terminal failures (including stream backoff and validation)
		// and successful deadline answers against the last clean history.
		if runErr != nil || res.Stats.StopReason == StopReasonDeadline {
			progress.updateUsage(cfg, initial, cumulativeUsage(), false)
		}
		if res.Stats.StopReason == StopReasonDeadline || res.Stats.StopReason == StopReasonTokens || errors.Is(runErr, context.DeadlineExceeded) {
			progress.expire()
		}
	}()
	resultStats := func() Stats {
		st := stats
		calls := map[string]int{}
		for k, v := range stats.ToolCalls {
			calls[k] = v
		}
		st.ToolCalls = calls
		return st
	}
	captureCheckpoint := func(completedTurn int) *TurnCheckpoint {
		if cfg.OnCheckpoint == nil || ctx.Err() != nil || completedTurn >= cfg.MaxTurns ||
			limitReminderUsed || contextFuseActive || stats.FormatRetries != 0 {
			return nil
		}
		cp := buildTurnCheckpoint(
			cpModel,
			completedTurn,
			baseHistoryLen,
			messages,
			cumulativeUsage(),
			stats,
			streaks.clone(),
		)
		cp.SearchCheckpointRounds, cp.SearchCheckpointFired = searchCheckpoint.state()
		cp.DegradedEffortCap = degradedEffortCap
		return &cp
	}

	defs := toolDefs(cfg.Tools)
	outputLimit := defaultOutputLimit(client, cfg.ContextWindow, cfg.Model)
	streamClient := client
	if outputLimit > 0 {
		flash.Streamer, flash.structured = client, cfg.Finish != nil
		flash.window = effectiveSafetyContextWindow(cfg.ContextWindow)
		streamClient = flash
	}
	var slowest time.Duration
	completingText := false
	for turn := startTurn; ; turn++ {
		if turn > cfg.MaxTurns {
			if stats.StopReason == StopReasonNone {
				stats.StopReason = StopReasonTurns
			}
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, ErrTurnLimit
		}
		cum := cumulativeUsage()
		if cfg.MaxTokens > 0 && cum.Total() >= cfg.MaxTokens && !limitReminderActive {
			if stats.StopReason == StopReasonNone {
				stats.StopReason = StopReasonTokens
			}
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, errTokenLimit
		}
		turnToolChoice := cfg.ToolChoice
		turnEffort := cfg.Effort
		if degradedEffortCap != "" {
			turnEffort = capEffortToLow(turnEffort)
		}
		turnMaxTokens := outputLimit
		if limitReminderActive || contextFuseActive || stats.FormatRetries > 0 || (cfg.MaxTurns > 0 && turn == cfg.MaxTurns) {
			turnToolChoice = llm.ToolChoiceNone
		}
		if contextFuseActive {
			// The output cap still bounds the final response. Preserve any
			// effort reduction from stream-drop recovery.
			if outputLimit > 0 {
				turnEffort = capEffortToLow(turnEffort)
			} else if !EffortScopedCache(client, cfg.Model) {
				turnEffort = ""
			}
		}
		if contextFuseActive || completingText {
			turnMaxTokens = wrapUpMaxTokens(cfg.ContextWindow)
		}
		req := llm.Request{
			Model:       cfg.Model,
			System:      cfg.System,
			Messages:    append([]llm.Message(nil), messages...),
			Tools:       defs,
			ToolChoice:  turnToolChoice,
			MaxTokens:   turnMaxTokens,
			Effort:      turnEffort,
			SessionID:   cfg.SessionID,
			IdleTimeout: cfg.IdleTimeout,
		}
		if outputLimit > 0 {
			if err := flash.beginTurn(&req, cfg.MaxTokens, cum.Total(), stats.FormatRetries > 0); err != nil {
				stats.StopReason = StopReasonContextWindow
				return Result{Messages: messages, Stats: resultStats()}, err
			}
		}
		if logged > len(messages) {
			logged = len(messages)
		}
		log(cfg.Logger, "request", map[string]any{"turn": turn, "new_messages": messages[logged:], "usage": cum})
		emitLive(cfg.OnLiveEvent, LiveEvent{Kind: LiveEventTurnStart, Turn: turn})
		logged = len(messages)
		stats.Turns = turn
		reqStart := time.Now()
		var turnTTFT time.Duration
		var firstRespOnce sync.Once
		fireFirstResp := func() {
			firstRespOnce.Do(func() {
				turnTTFT = time.Since(reqStart)
				if cfg.OnFirstResponse != nil {
					fn := cfg.OnFirstResponse
					cfg.OnFirstResponse = nil
					fn()
				}
			})
		}
		var onStreamEvent func(llm.Event)
		var onStreamRetry func(error, retryInfo)
		var onFailedUsage func(llm.Usage)
		releaseFirstResp := func() {
			if cfg.OnFirstResponse != nil {
				fn := cfg.OnFirstResponse
				cfg.OnFirstResponse = nil
				fn()
			}
		}
		if cfg.OnCheckpoint != nil || cfg.OnLiveEvent != nil {
			onFailedUsage = func(u llm.Usage) {
				progress.budgetOutput += u.BudgetOutputTokens()
				emitLive(cfg.OnLiveEvent, LiveEvent{Kind: LiveEventFailedUsage, Turn: turn, Usage: &u})
			}
		}
		if cfg.OnLiveEvent != nil || cfg.OnFirstResponse != nil || cfg.Logger != nil {
			currentTurn := turn
			if cfg.OnLiveEvent != nil {
				onStreamEvent = func(ev llm.Event) {
					switch ev.Kind {
					case llm.EventReasoningDelta:
						delta := ev.Text
						if ev.Reasoning != nil {
							if ev.Reasoning.Complete {
								break
							}
							if ev.Reasoning.TextDelta != "" {
								delta = ev.Reasoning.TextDelta
							}
						}
						if delta != "" {
							cfg.OnLiveEvent(LiveEvent{Kind: LiveEventReasoningDelta, Turn: currentTurn, Text: delta})
						}
					case llm.EventTextDelta:
						if ev.Text != "" {
							cfg.OnLiveEvent(LiveEvent{Kind: LiveEventTextDelta, Turn: currentTurn, Text: ev.Text})
						}
					}
				}
			}
			onStreamRetry = func(retryErr error, info retryInfo) {
				releaseFirstResp()
				if cfg.Logger != nil {
					log(cfg.Logger, "stream_retry", info.fields(currentTurn, retryErr))
				}
				if cfg.OnLiveEvent != nil {
					errText := ""
					if retryErr != nil {
						errText = truncateRunes(llm.SanitizeErrorText(retryErr.Error()), 160)
					}
					cfg.OnLiveEvent(LiveEvent{Kind: LiveEventTurnRetry, Turn: currentTurn, Error: errText})
				}
			}
		}
		reqMsgCount := len(req.Messages)
		reply, retryUsage, err := callWithRetries(ctx, streamClient, req, streamOptions{
			canFailover: cfg.CanFailover, first: fireFirstResp, event: onStreamEvent, retry: onStreamRetry,
			failedUsage: onFailedUsage, logger: cfg.Logger, totalDrops: &stats.StreamDrops,
			maxConsecutiveDrops: cfg.MaxConsecutiveStreamDrops, degradedEffortCap: &degradedEffortCap,
			keepEffort: completingText && EffortScopedCache(client, req.Model),
		})
		deltaUsage.Add(retryUsage)

		if elapsed := time.Since(reqStart); elapsed > slowest {
			slowest = elapsed
		}
		if err != nil {
			// A provider rejection overrides any earlier attempt-local reminder.
			if errors.Is(err, errTokenLimit) {
				stats.StopReason = StopReasonTokens
			} else if errors.Is(err, errRepairWindow) || contextWindowRejected(err) {
				stats.StopReason = StopReasonContextWindow
			} else if stats.StopReason == StopReasonNone {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
					stats.StopReason = StopReasonDeadline
				} else if cfg.RemainingTime != nil {
					if rem, _, ok := cfg.RemainingTime(); ok && rem <= 0 {
						stats.StopReason = StopReasonDeadline
					}
				}
			}
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, err
		}
		fireFirstResp()
		assistant, usage, stopReason := reply.message, reply.usage, reply.stopReason
		deltaUsage.Add(usage)
		progress.budgetOutput += usage.BudgetOutputTokens()
		lastPromptTokens := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
		estPromptTokens := 0
		if cfg.Observer != nil && lastPromptTokens == 0 {
			estPromptTokens = EstimatePromptTokens(cfg.System, req.Tools, req.Messages)
		}
		calls := toolUses(assistant)
		if cfg.Logger != nil {
			log(cfg.Logger, "stream_result", map[string]any{"turn": turn, "assistant": loggableAssistant(assistant), "usage": usage})
		}
		if cfg.OnLiveEvent != nil {
			u := usage
			cfg.OnLiveEvent(LiveEvent{Kind: LiveEventTurnDone, Turn: turn, StopReason: stopReason, Usage: &u})
		}
		messages = append(messages, assistant)
		if len(calls) == 0 {
			text := strings.TrimSpace(assistantText(assistant))
			log(cfg.Logger, "final", map[string]any{"turn": turn, "text": text})
			raw, feedback, finishErr := cfg.finishReply(text, reply, stats.FormatRetries)
			useRecovery := false
			if outputLimit > 0 && truncatedStop(stopReason) {
				// Keep the role pair and evidence, but never replay the
				// truncated draft or its reasoning on a bounded request.
				messages[len(messages)-1] = llm.TextMessage("assistant", "[Incomplete reply omitted at the output limit.]")
				compact := compactReplyFeedback(cfg.Finish != nil, stats.FormatRetries+1)
				if flash.low && !flash.used && !completingText && stats.FormatRetries < maxFormatRetries && (stopReason == "length" || stopReason == "max_tokens") {
					compact = flash.feedback(false)
					useRecovery = true
				}
				if cfg.TextCompletion != nil {
					feedback += " " + compact
				} else {
					feedback = compact
				}
			}
			observeFinal := func(injected string) {
				if cfg.Observer != nil {
					cfg.Observer.OnTurn(TurnEvent{
						Turn:                  turn,
						TTFT:                  turnTTFT,
						ActiveDuration:        time.Since(reqStart),
						Usage:                 usage,
						PromptTokens:          lastPromptTokens,
						EstimatedPromptTokens: estPromptTokens,
						StopReason:            stats.StopReason,
						InjectedCause:         injected,
						Timestamp:             time.Now(),
					})
				}
			}
			if finishErr == nil {
				observeFinal("")
				if completingText {
					// Keep the evidence but omit the partial answer and repair
					// request from the history inherited by later agents.
					messages = append(messages[:len(messages)-3], assistant)
				}
				return Result{Text: text, Raw: append(json.RawMessage(nil), raw...), Usage: deltaUsage, Messages: messages, Stats: resultStats()}, nil
			}
			if cfg.TextCompletion != nil && ctx.Err() != nil {
				observeFinal("")
				return Result{Messages: messages, Stats: resultStats()}, ctx.Err()
			}
			if cfg.TextCompletion == nil && stats.FormatRetries >= maxFormatRetries {
				observeFinal("")
				return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("final reply unusable after %d retries: %v", maxFormatRetries, finishErr)
			}
			next := append(messages, llm.TextMessage("user", feedback))
			if outputLimit > 0 && !flash.prepareRepair(req, next, usage, truncatedStop(stopReason)) {
				stats.StopReason = StopReasonContextWindow
				observeFinal("")
				if cfg.TextCompletion != nil {
					return Result{Messages: messages, Stats: resultStats()}, ErrIncompleteText
				}
				return Result{Messages: messages, Stats: resultStats()}, errRepairWindow
			}
			if cfg.TextCompletion != nil {
				if degradedEffortCap != "" {
					req.Effort = capEffortToLow(req.Effort)
				}
				if reason := prepareTextCompletion(client, &cfg, turn, cumulativeUsage().Total(), lastPromptTokens, req, next); reason != StopReasonNone {
					if stats.StopReason == StopReasonNone {
						stats.StopReason = reason
					}
					observeFinal("")
					return Result{Messages: messages, Stats: resultStats()}, ErrIncompleteText
				}
				cfg.MaxTurns = turn + 1
				completingText = true
			}
			flash.used = flash.used || useRecovery
			// Persist accounting and the one-shot recovery decision together.
			// Only this live attempt can see the correction prompt.
			progress.updateUsage(cfg, initial, cumulativeUsage(), false)
			stats.FormatRetries++
			messages = next
			observeFinal("format_retry")
			continue
		}
		for _, call := range calls {
			stats.ToolCalls[call.Name]++
		}
		toolStart := time.Now()
		toolCfg := cfg
		toolCfg.ToolChoice = turnToolChoice
		results, toolDurations := executeCallsTimedForTurn(ctx, toolCfg, turn, messages, calls, streaks, &reads)
		toolWallDur := time.Since(toolStart)
		messages = append(messages, llm.Message{Role: "user", Parts: results})
		turnsLeft := cfg.MaxTurns - turn
		checkTimeNear := func() bool {
			if cfg.RemainingTime != nil {
				if rem, total, ok := cfg.RemainingTime(); ok {
					return rem <= max(total/5, 2*slowest)
				}
				return false
			}
			if hasDeadline {
				return time.Until(deadline) <= max(totalTime/5, 2*slowest)
			}
			return false
		}
		cumAfter := cumulativeUsage()
		tokenNear := cfg.MaxTokens > 0 && float64(cumAfter.Total()) >= 0.9*float64(cfg.MaxTokens)
		timeNear := checkTimeNear()
		estNextTokens, contextNear := checkWindowSafetyFuse(cfg.ContextWindow, lastPromptTokens, cfg.System, req.Tools, messages, reqMsgCount)
		var limitReason StopReason
		switch {
		case timeNear:
			limitReason = StopReasonDeadline
		case contextNear:
			limitReason = StopReasonContextWindow
		case tokenNear:
			limitReason = StopReasonTokens
		case turnsLeft <= 2:
			limitReason = StopReasonTurns
		}
		var injectedCause, wrapUpCause string
		if turnToolChoice == llm.ToolChoiceNone {
			// Account for the request as sent, before this turn can newly
			// trigger a limit reminder. Expired budgets keep only usage.
			rejected := !contextFuseActive && !timeNear && !tokenNear && stats.StopReason != StopReasonDeadline && stats.StopReason != StopReasonTokens
			progress.updateUsage(cfg, initial, cumAfter, rejected)
		} else {
			searchCheckpoint.recordRound(cfg.Tools, calls)
		}
		if turnToolChoice != llm.ToolChoiceNone && searchCheckpoint.shouldFire(limitReminderUsed || limitReminderActive || limitReason != StopReasonNone) {
			if searchCheckpoint.apply(&messages, frozenEnd) {
				stats.SearchCheckpointFired = true
				injectedCause = "search_checkpoint"
			}
		}
		// Capture the completed tool round before injecting attempt-local reminders.
		// A wrap-up or failed final reply must never replace the last clean turn.
		var snapshot *TurnCheckpoint
		if !contextNear && turnToolChoice != llm.ToolChoiceNone && (cfg.MaxTokens <= 0 || cumAfter.Total() < cfg.MaxTokens) {
			snapshot = captureCheckpoint(turn)
		}
		if contextNear {
			// The fuse can replace or remove previous tool results.
			reads = contextReads{}
			contextFuseActive = true
			win := effectiveSafetyContextWindow(cfg.ContextWindow)
			maxIn := maxInputBudget(win)
			reminderOverhead := EstimateTextTokens(limitReminderText)
			saved := 0
			if need := estNextTokens + reminderOverhead + 64 - maxIn; need > 0 {
				// Prefer trimming new output over rewriting tokens already
				// cached by the previous request. Keep every call paired.
				saved = trimToolResultsForWrapUp(messages, max(frozenEnd, reqMsgCount), need)
				if saved < need {
					saved += trimToolResultsForWrapUp(messages[:reqMsgCount], frozenEnd, need-saved)
				}
			}
			hardInputCap := win - wrapUpMaxTokens(win) - 32
			if remaining := estNextTokens - saved + reminderOverhead - hardInputCap; remaining > 0 {
				compactTailForWrapUp(&messages, frozenEnd, remaining)
				if logged > len(messages) {
					logged = len(messages)
				}
			}
		}
		if !limitReminderUsed && limitReason != StopReasonNone {
			limitReminderUsed = true
			stats.LimitReminderFired = true
			stats.StopReason = limitReason
			limitReminderActive = true
			appendInlineReminder(&messages, frozenEnd, limitReminderText)
			if limitReason == StopReasonContextWindow {
				injectedCause = "safety_fuse"
			} else {
				injectedCause = "limit_reminder"
			}
		} else if !limitReminderActive && cfg.WrapUpSignal != nil {
			select {
			case hint, ok := <-cfg.WrapUpSignal:
				if ok && !slices.Contains(wrapUpCauses, hint.Cause) && appendAttemptReminder(&messages, frozenEnd, hint.Text) {
					// A queued hint can still lose to a hard stop or a failed turn.
					// Only record a cause once it is present in this transcript.
					wrapUpCauses = append(wrapUpCauses, hint.Cause)
					injectedCause, wrapUpCause = hint.Cause, hint.Cause
				}
			default:
			}
		}
		if snapshot != nil {
			progress.save(*snapshot, wrapUpCause, limitReason == StopReasonDeadline || limitReason == StopReasonTokens)
		} else if ctx.Err() != nil && turnToolChoice != llm.ToolChoiceNone {
			// The model was already billed before tool execution was canceled.
			// Keep the previous turn, never the interrupted tool results.
			progress.updateUsage(cfg, initial, cumAfter, false)
		}
		if cfg.Observer != nil {
			cfg.Observer.OnTurn(TurnEvent{
				Turn:                  turn,
				TTFT:                  turnTTFT,
				ActiveDuration:        time.Since(reqStart),
				ToolDuration:          toolWallDur,
				Usage:                 usage,
				PromptTokens:          lastPromptTokens,
				EstimatedPromptTokens: estPromptTokens,
				ToolCalls:             ExtractToolCallRecords(calls, results, toolDurations),
				StopReason:            stats.StopReason,
				InjectedCause:         injectedCause,
				Timestamp:             time.Now(),
			})
		}
		// A tool call consumed the only text correction. Its paired error
		// belongs in this result, never in a resumable transcript.
		if completingText {
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, ErrIncompleteText
		}
		// Keep a hard limit latched until the agent exits. Give a provider
		// that ignored tool_choice a bounded chance to submit final text.
		// The rejected calls above still receive paired error results.
		if turnToolChoice == llm.ToolChoiceNone {
			disabledToolTurns++
			if disabledToolTurns > maxFormatRetries {
				// The final refusal can itself trigger the first hard limit.
				return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, &DisabledToolsError{Reason: stats.StopReason}
			}
		}
	}
}

func findTool(tools []Tool, name string) Tool {
	for _, t := range tools {
		if t.Name() == name {
			return t
		}
	}
	return nil
}

func toolDefs(tools []Tool) []llm.ToolDef {
	out := make([]llm.ToolDef, 0, len(tools))
	for _, t := range tools {
		out = append(out, llm.ToolDef{Name: t.Name(), Description: t.Description(), Schema: t.Schema()})
	}
	return out
}

func toolUses(m llm.Message) []*llm.ToolUse {
	var out []*llm.ToolUse
	for _, p := range m.Parts {
		if p.Kind == llm.PartToolUse && p.ToolUse != nil {
			out = append(out, p.ToolUse)
		}
	}
	return out
}

const maxParallelToolCalls = readlimit.RoundLimit

type callExecution struct {
	part             llm.Part
	normalizedArgs   json.RawMessage
	exemptFromStreak bool
	duration         time.Duration
}

func executeCalls(ctx context.Context, cfg RunConfig, messages []llm.Message, calls []*llm.ToolUse) []llm.Part {
	return executeCallsWithStreaks(ctx, cfg, messages, calls, nil)
}

func executeCallsWithStreaks(ctx context.Context, cfg RunConfig, messages []llm.Message, calls []*llm.ToolUse, streaks *toolFailureStreak) []llm.Part {
	results, _ := executeCallsTimedForTurn(ctx, cfg, 0, messages, calls, streaks, &contextReads{})
	return results
}

func executeCallsTimedForTurn(ctx context.Context, cfg RunConfig, turn int, messages []llm.Message, calls []*llm.ToolUse, streaks *toolFailureStreak, reads *contextReads) ([]llm.Part, []time.Duration) {
	execs := make([]callExecution, len(calls))
	results := make([]llm.Part, len(calls))
	durations := make([]time.Duration, len(calls))
	ctx = readlimit.WithLimit(ctx, maxParallelToolCalls)
	scheduleCalls(cfg.Tools, calls, func(i int, group *readGroup) {
		call := calls[i]
		if err := ctx.Err(); err != nil {
			execs[i] = callExecution{part: toolResultPart(*call, err.Error(), true), exemptFromStreak: true}
			return
		}
		var started time.Time
		var summary string
		toolID := call.ID
		if toolID == "" {
			toolID = fmt.Sprintf("t%d#%d:%s", turn, i, call.Name)
		}
		if cfg.OnLiveEvent != nil {
			started = time.Now()
			summary = summarizeToolArgs(call.Name, call.Args)
			cfg.OnLiveEvent(LiveEvent{
				Kind:        LiveEventToolStart,
				Turn:        turn,
				ToolID:      toolID,
				Tool:        call.Name,
				ArgsSummary: summary,
			})
		}
		execs[i] = executeOneResult(ctx, cfg, call, group)
		if cfg.OnLiveEvent != nil {
			part := execs[i].part
			isErr := part.ToolResult != nil && part.ToolResult.IsError
			errText := ""
			if isErr {
				errText = truncateRunes(llm.SanitizeErrorText(part.ToolResult.Content), 160)
			}
			cfg.OnLiveEvent(LiveEvent{
				Kind:        LiveEventToolDone,
				Turn:        turn,
				ToolID:      toolID,
				Tool:        call.Name,
				ArgsSummary: summary,
				DurationMs:  time.Since(started).Milliseconds(),
				IsError:     isErr,
				Error:       errText,
			})
		}
	})
	toolSucceeded := map[string]bool{}
	toolFailed := map[string]bool{}
	for i, call := range calls {
		durations[i] = execs[i].duration
		if len(execs[i].normalizedArgs) > 0 {
			call.Args = execs[i].normalizedArgs
		} else if !json.Valid(call.Args) {
			// Rejected calls still need a paired history entry. A truncated
			// RawMessage would break every subsequent checkpoint. Only replace
			// it after execution has failed, keeping the error for the model.
			call.Args = json.RawMessage(`{}`)
		}
		part := execs[i].part
		if part.ToolResult == nil {
			continue
		}
		if !part.ToolResult.IsError {
			toolSucceeded[call.Name] = true
		} else if !execs[i].exemptFromStreak {
			toolFailed[call.Name] = true
		}
	}
	roundCounts := map[string]int{}
	if streaks != nil {
		for name := range toolSucceeded {
			streaks.reset(name)
		}
		for name := range toolFailed {
			if !toolSucceeded[name] {
				roundCounts[name] = streaks.record(name)
			}
		}
	}
	for i, call := range calls {
		part := execs[i].part
		if part.ToolResult != nil {
			if !part.ToolResult.IsError {
				part.ToolResult.Content = reads.dedup(messages, call, part.ToolResult.Content)
			} else if count, ok := roundCounts[call.Name]; ok && !execs[i].exemptFromStreak {
				part.ToolResult.Content = formatFailureEscalation(call.Name, count, part.ToolResult.Content)
			}
		}
		results[i] = part
	}
	return results, durations
}

func executeOne(ctx context.Context, cfg RunConfig, call *llm.ToolUse) llm.Part {
	return executeOneResult(ctx, cfg, call, nil).part
}

func executeOneResult(ctx context.Context, cfg RunConfig, call *llm.ToolUse, group *readGroup) (res callExecution) {
	// Some gateways still emit tool calls with tool_choice=none. Keep the
	// call/result pair intact without performing any more work on their behalf.
	if cfg.ToolChoice == llm.ToolChoiceNone {
		return callExecution{
			part:             toolResultPart(*call, "Tools are disabled for this turn. Give your final reply now using the evidence already provided.", true),
			exemptFromStreak: true,
		}
	}
	tool := findTool(cfg.Tools, call.Name)
	if tool == nil {
		return callExecution{part: toolResultPart(*call, "unknown tool: "+call.Name, true)}
	}
	defer func() {
		if r := recover(); r != nil {
			res = callExecution{part: toolResultPart(*call, fmt.Sprintf("tool panic: %v", r), true)}
		}
	}()
	args, err := structured.NormalizeToolArgs(call.Args, tool.Schema())
	if err != nil {
		return callExecution{part: toolResultPart(*call, fmt.Sprintf("invalid arguments: %v", err), true)}
	}
	if call.Name != "read_files" {
		release, err := readlimit.Acquire(ctx)
		if err != nil {
			return callExecution{part: toolResultPart(*call, err.Error(), true), exemptFromStreak: ctx.Err() != nil}
		}
		ctx, release = readlimit.Bind(ctx, release)
		defer release()
	}
	started := time.Now()
	group.preload(ctx, tool)
	var page ReadPage
	var out string
	if store, ok := tool.(*OutputStore); ok {
		out, err = store.readPage(ctx, args, cfg.outputLimit(), &page)
	} else {
		out, err = tool.Call(ctx, args)
	}
	toolDur := time.Since(started)
	perf.JobFrom(ctx).AddTool(toolDur)
	if err != nil {
		return callExecution{
			part:             toolResultPart(*call, err.Error(), true),
			normalizedArgs:   args,
			exemptFromStreak: ctx.Err() != nil || isExploratoryNotFoundError(err),
			duration:         toolDur,
		}
	}
	if err := ctx.Err(); err != nil {
		return callExecution{part: toolResultPart(*call, err.Error(), true), normalizedArgs: args, exemptFromStreak: true, duration: toolDur}
	}
	if cfg.OnReadPage != nil && len(page.Windows) > 0 {
		cfg.OnReadPage(page)
	}
	normalizedCall := *call
	normalizedCall.Args = args
	part := modelOutput(ctx, cfg, &normalizedCall, out)
	return callExecution{
		part:             part,
		normalizedArgs:   args,
		exemptFromStreak: ctx.Err() != nil,
		duration:         toolDur,
	}
}

func toolResultPart(call llm.ToolUse, content string, isError bool) llm.Part {
	if isError && len(content) > ModelOutputCap {
		content = llm.SanitizeErrorText(content)
	}
	return llm.Part{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: call.ID, Content: content, IsError: isError}}
}

var (
	retryBaseDelay          = 2 * time.Second
	retryRateLimitBaseDelay = 5 * time.Second
	retryMaxDelay           = 60 * time.Second
	retryJitter             = func(maxExtra time.Duration) time.Duration {
		if maxExtra <= 0 {
			return 0
		}
		return time.Duration(rand.Int64N(int64(maxExtra) + 1))
	}
)

func retryDelayFor(err error, retryNum int) (time.Duration, bool) {
	if !retryable(err) {
		return 0, false
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.RetryAfter > 0 || !httpErr.RetryAfterAt.IsZero() {
			delay := httpErr.RetryAfter
			if !httpErr.RetryAfterAt.IsZero() {
				delay = max(0, time.Until(httpErr.RetryAfterAt))
			}
			if delay > retryMaxDelay {
				return 0, false
			}
			extra := min(delay/4, 2*time.Second)
			return min(delay+retryJitter(extra), retryMaxDelay), true
		}
		if httpErr.StatusCode == http.StatusTooManyRequests {
			if httpErr.UsageWindowLimited() {
				return 0, false
			}
			delay := min(time.Duration(1<<uint(retryNum-1))*retryRateLimitBaseDelay, retryMaxDelay)
			return min(delay+retryJitter(delay/4), retryMaxDelay), true
		}
	}
	delay := min(time.Duration(1<<uint(retryNum-1))*retryBaseDelay, retryMaxDelay)
	return min(delay+retryJitter(delay/4), retryMaxDelay), true
}

func stepDownEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "high", "medium":
		return "low"
	case "low", "minimal":
		return ""
	case "none":
		return "none"
	default:
		return ""
	}
}

func capEffortToLow(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "high", "medium":
		return "low"
	default:
		return effort
	}
}

func isEmptyOrTruncatedStreamDrop(ctx context.Context, err error, attemptUsage llm.Usage) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var closedErr *llm.StreamClosedError
	if errors.As(err, &closedErr) {
		return closedErr.Truncated || (attemptUsage.Total() == 0 && attemptUsage.Reasoning == 0)
	}
	var idleErr *llm.StreamIdleError
	if errors.As(err, &idleErr) {
		return attemptUsage.Total() == 0 && attemptUsage.Reasoning == 0
	}
	return false
}

type streamOptions struct {
	canFailover         func() bool
	first               func()
	event               func(llm.Event)
	retry               func(error, retryInfo)
	failedUsage         func(llm.Usage)
	logger              Logger
	totalDrops          *int
	maxConsecutiveDrops int
	degradedEffortCap   *string
	keepEffort          bool
}

func callWithRetries(ctx context.Context, client Streamer, req llm.Request, opts streamOptions) (streamReply, llm.Usage, error) {
	maxConsecutiveDrops := opts.maxConsecutiveDrops
	if maxConsecutiveDrops <= 0 {
		maxConsecutiveDrops = defaultMaxConsecutiveStreamDrops
	}
	// A successful turn ends this retry loop and resets the consecutive count.
	drops := 0
	origEffort := req.Effort
	steppedDownToLow := false
	var last error
	var failedUsage llm.Usage
	var failedTime time.Duration
	for attempt := 0; attempt < 4; attempt++ {
		observe := opts.event
		info := retryInfo{start: time.Now(), attempt: attempt + 1}
		if opts.retry != nil {
			observe = info.observe(observe)
		}
		reply, err := consumeStream(ctx, client, req, opts.first, observe)
		if err == nil {
			if steppedDownToLow && opts.degradedEffortCap != nil && *opts.degradedEffortCap == "" {
				*opts.degradedEffortCap = "low"
			}
			return reply, failedUsage, nil
		}
		failedUsage.Add(reply.usage)
		// A failed request can still be billed. Publish it once, without
		// treating the failed response as a completed turn or a cache probe.
		if opts.failedUsage != nil && reply.usage != (llm.Usage{}) {
			opts.failedUsage(reply.usage)
		}
		info.elapsed = time.Since(info.start)
		failedTime += info.elapsed
		last = err
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return streamReply{}, failedUsage, err
			}
			return streamReply{}, failedUsage, ctx.Err()
		}
		if isEmptyOrTruncatedStreamDrop(ctx, err, reply.usage) {
			drops++
			if opts.totalDrops != nil {
				*opts.totalDrops++
			}
			nextEffort := req.Effort
			if !opts.keepEffort {
				nextEffort = stepDownEffort(req.Effort)
			}
			log(opts.logger, "stream_drop", map[string]any{
				"attempt":           attempt + 1,
				"consecutive_drops": drops,
				"max_drops":         maxConsecutiveDrops,
				"effort":            req.Effort,
				"next_effort":       nextEffort,
				"error":             llm.SanitizeErrorText(err.Error()),
			})
			if drops >= maxConsecutiveDrops {
				return streamReply{}, failedUsage, &llm.StreamBreakerError{Drops: drops, Cause: last}
			}
			if nextEffort != req.Effort {
				if nextEffort == "low" && capEffortToLow(origEffort) == "low" && strings.ToLower(strings.TrimSpace(origEffort)) != "low" {
					steppedDownToLow = true
				}
				req.Effort = nextEffort
			}
		}
		// Hand off empty or slow responses after one replay only when
		// another endpoint is available. Exclude backoff from provider time.
		slow := req.IdleTimeout > 0 && failedTime >= req.IdleTimeout
		if attempt == 3 || attempt >= 1 && (err == emptyStream || slow) && opts.canFailover != nil && opts.canFailover() {
			break
		}
		delay, ok := retryDelayFor(err, attempt+1)
		if !ok {
			return streamReply{}, failedUsage, err
		}
		if flash, ok := client.(*flashRecovery); ok {
			flash.observeInput(req, reply.usage)
			if limitErr := flash.boundOutput(&req, failedUsage.Total()); limitErr != nil {
				return streamReply{}, failedUsage, limitErr
			}
		}
		if opts.retry != nil {
			info.delay = delay
			opts.retry(last, info)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return streamReply{}, failedUsage, ctx.Err()
		case <-timer.C:
		}
	}
	return streamReply{}, failedUsage, last
}

func retryable(err error) bool {
	return llm.IsTransientError(err)
}

func assistantText(msg llm.Message) string {
	var b strings.Builder
	for _, part := range msg.Parts {
		if part.Kind == llm.PartText {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func truncatedStop(stopReason string) bool {
	switch stopReason {
	case "length", "max_tokens", "incomplete":
		return true
	}
	return false
}

func log(logger Logger, kind string, value any) {
	if logger != nil {
		logger.Log(kind, value)
	}
}

func trimIncompleteUTF8(s string, end int) int {
	if end <= 0 {
		return 0
	}
	if end >= len(s) {
		return len(s)
	}
	start := end - 1
	for start > 0 && end-start < utf8.UTFMax && !utf8.RuneStart(s[start]) {
		start--
	}
	if !utf8.FullRuneInString(s[start:end]) {
		return start
	}
	return end
}
