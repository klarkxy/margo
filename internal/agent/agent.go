package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"net/http"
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
	MaxTurns                  int
	MaxTokens                 int
	ContextWindow             int
	ToolOutputCap             int
	SearchCheckpointAfter     int
	SearchCheckpointText      string
	WrapUpSignal              <-chan string
	IdleTimeout               time.Duration
	MaxConsecutiveStreamDrops int
	RemainingTime             func() (remaining time.Duration, total time.Duration, ok bool)
	History                   []llm.Message
	Resume                    *TurnCheckpoint
	OnCheckpoint              func(TurnCheckpoint)
	Logger                    Logger
	Observer                  Observer
	OnFirstResponse           func()
	OnReadPage                func(ReadPage)
	OnLiveEvent               func(LiveEvent)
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
	var deltaUsage llm.Usage
	var priorUsage llm.Usage
	stats := Stats{ToolCalls: map[string]int{}}
	streaks := newToolFailureStreak(nil)
	limitReminderUsed := false
	limitReminderActive := false
	contextFuseActive := false
	peerWrapUpFired := false
	priorSearchRounds := 0
	priorSearchFired := false
	startTurn := 1
	maxStreamDrops := cfg.MaxConsecutiveStreamDrops
	if maxStreamDrops <= 0 {
		maxStreamDrops = defaultMaxConsecutiveStreamDrops
	}
	consecutiveStreamDrops := 0
	degradedEffortCap := ""

	if cfg.Resume.ValidFor(cpModel, baseHistoryLen) {
		messages = CloneMessagesWithCacheMarks(cfg.Resume.Messages, cfg.Resume.CacheMarks)
		priorUsage = cfg.Resume.PriorUsage
		stats.Turns = cfg.Resume.CompletedTurns
		for k, v := range cfg.Resume.ToolCalls {
			stats.ToolCalls[k] = v
		}
		stats.LimitReminderFired = cfg.Resume.LimitReminderFired
		stats.StopReason = cfg.Resume.StopReason
		stats.FormatRetries = cfg.Resume.FormatRetries
		stats.SearchCheckpointFired = cfg.Resume.SearchCheckpointFired
		stats.StreamDrops = cfg.Resume.StreamDrops
		streaks = newToolFailureStreak(cfg.Resume.ToolFailureStreaks)
		limitReminderUsed = cfg.Resume.LimitReminderUsed
		limitReminderActive = cfg.Resume.LimitReminderActive
		contextFuseActive = cfg.Resume.ContextFuseActive || cfg.Resume.StopReason == StopReasonContextWindow
		priorSearchRounds = cfg.Resume.SearchCheckpointRounds
		priorSearchFired = cfg.Resume.SearchCheckpointFired
		degradedEffortCap = cfg.Resume.DegradedEffortCap
		startTurn = cfg.Resume.CompletedTurns + 1
	} else {
		messages = append([]llm.Message(nil), cfg.History...)
		if len(initial) > 0 {
			messages = append(messages, llm.Message{Role: "user", Parts: append([]llm.Part(nil), initial...)})
		}
	}

	logged := len(messages)
	frozenEnd := frozenPrefixLen(baseHistoryLen, len(initial), messages)
	searchCheckpoint := newSearchCheckpointTracker(cfg.SearchCheckpointAfter, cfg.SearchCheckpointText, priorSearchRounds, priorSearchFired)
	defer func() {
		res.Usage = deltaUsage
	}()
	cumulativeUsage := func() llm.Usage {
		u := priorUsage
		u.Add(deltaUsage)
		return u
	}
	resultStats := func() Stats {
		st := stats
		calls := map[string]int{}
		for k, v := range stats.ToolCalls {
			calls[k] = v
		}
		st.ToolCalls = calls
		return st
	}
	emitCheckpoint := func(completedTurn int) {
		if cfg.OnCheckpoint == nil {
			return
		}
		cp := buildTurnCheckpoint(
			cpModel,
			completedTurn,
			baseHistoryLen,
			messages,
			cumulativeUsage(),
			stats,
			streaks.clone(),
			limitReminderUsed,
			limitReminderActive,
			contextFuseActive,
		)
		cp.SearchCheckpointRounds, cp.SearchCheckpointFired = searchCheckpoint.state()
		cp.DegradedEffortCap = degradedEffortCap
		cfg.OnCheckpoint(cp)
	}

	var slowest time.Duration
	for turn := startTurn; ; turn++ {
		if turn > cfg.MaxTurns {
			if stats.StopReason == StopReasonNone {
				stats.StopReason = StopReasonTurns
			}
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached turn limit without a final reply")
		}
		cum := cumulativeUsage()
		if cfg.MaxTokens > 0 && cum.Total() >= cfg.MaxTokens && !limitReminderActive {
			if stats.StopReason == StopReasonNone {
				stats.StopReason = StopReasonTokens
			}
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached token limit without a final reply")
		}
		turnToolChoice := cfg.ToolChoice
		turnEffort := cfg.Effort
		if degradedEffortCap != "" {
			turnEffort = capEffortToLow(turnEffort)
		}
		turnMaxTokens := 0
		if limitReminderActive || contextFuseActive || stats.FormatRetries > 0 || (cfg.MaxTurns > 0 && turn == cfg.MaxTurns) {
			turnToolChoice = llm.ToolChoiceNone
		}
		if contextFuseActive {
			turnEffort = ""
			turnMaxTokens = wrapUpMaxTokens(cfg.ContextWindow)
		}
		req := llm.Request{
			Model:       cfg.Model,
			System:      cfg.System,
			Messages:    append([]llm.Message(nil), messages...),
			Tools:       toolDefs(cfg.Tools),
			ToolChoice:  turnToolChoice,
			MaxTokens:   turnMaxTokens,
			Effort:      turnEffort,
			SessionID:   cfg.SessionID,
			IdleTimeout: cfg.IdleTimeout,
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
		var onStreamRetry func(error)
		releaseFirstResp := func() {
			if cfg.OnFirstResponse != nil {
				fn := cfg.OnFirstResponse
				cfg.OnFirstResponse = nil
				fn()
			}
		}
		if cfg.OnLiveEvent != nil || cfg.OnFirstResponse != nil {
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
			onStreamRetry = func(retryErr error) {
				releaseFirstResp()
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
		events, retryUsage, err := callWithRetriesTracked(
			ctx, client, req, fireFirstResp, onStreamEvent, onStreamRetry,
			cfg.Logger, &consecutiveStreamDrops, &stats.StreamDrops, maxStreamDrops, &degradedEffortCap,
		)
		deltaUsage.Add(retryUsage)
		if elapsed := time.Since(reqStart); elapsed > slowest {
			slowest = elapsed
		}
		if err != nil {
			if stats.StopReason == StopReasonNone {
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
		assistant, usage, stopReason := assembleAssistant(events)
		deltaUsage.Add(usage)
		lastPromptTokens := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
		estPromptTokens := 0
		if cfg.Observer != nil {
			estPromptTokens = EstimatePromptTokens(cfg.System, req.Tools, req.Messages)
		}
		calls := toolUses(assistant)
		log(cfg.Logger, "stream_result", map[string]any{"turn": turn, "assistant": assistant, "usage": usage})
		if cfg.OnLiveEvent != nil {
			u := usage
			cfg.OnLiveEvent(LiveEvent{Kind: LiveEventTurnDone, Turn: turn, StopReason: stopReason, Usage: &u})
		}
		messages = append(messages, assistant)
		if limitReminderActive {
			limitReminderActive = false
		}
		if len(calls) == 0 {
			text := strings.TrimSpace(assistantText(assistant))
			log(cfg.Logger, "final", map[string]any{"turn": turn, "text": text})
			var raw json.RawMessage
			var finishErr error
			var feedback string
			switch {
			case truncatedStop(stopReason):
				finishErr = errors.New("final reply was cut off at the output length limit")
				if cfg.Finish == nil {
					feedback = "Your final reply was cut off at the output length limit. Reply again with the complete text, written more briefly so it fits."
				} else {
					feedback = "Your final reply was cut off at the output length limit. Reply again with the complete JSON, and keep the text fields short so it fits."
				}
			case text == "":
				finishErr = errors.New("final reply was empty")
				feedback = "Your reply was empty. Give your final reply as your task describes."
			case cfg.Finish != nil:
				raw, finishErr = cfg.Finish(text)
				if finishErr == nil && cfg.RetryFinish != nil && stats.FormatRetries < maxFormatRetries {
					finishErr = cfg.RetryFinish(raw)
				}
				if finishErr != nil {
					feedback = fmt.Sprintf("Your final reply could not be used: %v. Reply again with only the JSON, in the format your task asks for.", finishErr)
				}
			}
			if finishErr == nil {
				if cfg.Observer != nil {
					cfg.Observer.OnTurn(TurnEvent{
						Turn:                  turn,
						TTFT:                  turnTTFT,
						ActiveDuration:        time.Since(reqStart),
						Usage:                 usage,
						PromptTokens:          lastPromptTokens,
						EstimatedPromptTokens: estPromptTokens,
						StopReason:            stats.StopReason,
						Timestamp:             time.Now(),
					})
				}
				return Result{Text: text, Raw: append(json.RawMessage(nil), raw...), Usage: deltaUsage, Messages: messages, Stats: resultStats()}, nil
			}
			if stats.FormatRetries >= maxFormatRetries {
				if cfg.Observer != nil {
					cfg.Observer.OnTurn(TurnEvent{
						Turn:                  turn,
						TTFT:                  turnTTFT,
						ActiveDuration:        time.Since(reqStart),
						Usage:                 usage,
						PromptTokens:          lastPromptTokens,
						EstimatedPromptTokens: estPromptTokens,
						StopReason:            stats.StopReason,
						Timestamp:             time.Now(),
					})
				}
				return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("final reply unusable after %d retries: %v", maxFormatRetries, finishErr)
			}
			stats.FormatRetries++
			messages = append(messages, llm.TextMessage("user", feedback))
			if cfg.Observer != nil {
				cfg.Observer.OnTurn(TurnEvent{
					Turn:                  turn,
					TTFT:                  turnTTFT,
					ActiveDuration:        time.Since(reqStart),
					Usage:                 usage,
					PromptTokens:          lastPromptTokens,
					EstimatedPromptTokens: estPromptTokens,
					StopReason:            stats.StopReason,
					InjectedCause:         "format_retry",
					Timestamp:             time.Now(),
				})
			}
			emitCheckpoint(turn)
			continue
		}
		for _, call := range calls {
			stats.ToolCalls[call.Name]++
		}
		toolStart := time.Now()
		results, toolDurations := executeCallsTimedForTurn(ctx, cfg, turn, messages, calls, streaks)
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
		var injectedCause string
		searchCheckpoint.recordRound(cfg.Tools, calls)
		if searchCheckpoint.shouldFire(limitReminderUsed || limitReminderActive || limitReason != StopReasonNone) {
			if searchCheckpoint.apply(&messages, frozenEnd) {
				stats.SearchCheckpointFired = true
				injectedCause = "search_checkpoint"
			}
		}
		if contextNear {
			contextFuseActive = true
			win := effectiveSafetyContextWindow(cfg.ContextWindow)
			maxIn := maxInputBudget(win)
			reminderOverhead := EstimateTextTokens(limitReminderText)
			saved := 0
			if need := estNextTokens + reminderOverhead + 64 - maxIn; need > 0 {
				saved = trimToolResultsForWrapUp(messages, frozenEnd, need)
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
		} else if !peerWrapUpFired && !limitReminderActive && cfg.WrapUpSignal != nil {
			select {
			case msg, ok := <-cfg.WrapUpSignal:
				if ok && appendInlineReminder(&messages, frozenEnd, msg) {
					peerWrapUpFired = true
					injectedCause = "peer_wrapup"
				}
			default:
			}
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
		emitCheckpoint(turn)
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
	results, _ := executeCallsTimedForTurn(ctx, cfg, 0, messages, calls, streaks)
	return results
}

func executeCallsTimedForTurn(ctx context.Context, cfg RunConfig, turn int, messages []llm.Message, calls []*llm.ToolUse, streaks *toolFailureStreak) ([]llm.Part, []time.Duration) {
	priorReads := collectContextReads(messages)
	execs := make([]callExecution, len(calls))
	results := make([]llm.Part, len(calls))
	durations := make([]time.Duration, len(calls))
	ctx = readlimit.WithLimit(ctx, maxParallelToolCalls)
	scheduleCalls(cfg.Tools, calls, func(i int) {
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
		execs[i] = executeOneResult(ctx, cfg, call)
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
				part.ToolResult.Content, priorReads = dedupAndRecordCallResult(call, part.ToolResult.Content, priorReads)
			} else if count, ok := roundCounts[call.Name]; ok && !execs[i].exemptFromStreak {
				part.ToolResult.Content = formatFailureEscalation(call.Name, count, part.ToolResult.Content)
			}
		}
		results[i] = part
	}
	return results, durations
}

func executeOne(ctx context.Context, cfg RunConfig, call *llm.ToolUse) llm.Part {
	return executeOneResult(ctx, cfg, call).part
}

func executeOneResult(ctx context.Context, cfg RunConfig, call *llm.ToolUse) (res callExecution) {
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
		if httpErr.RetryAfter > 0 {
			if httpErr.RetryAfter > retryMaxDelay {
				return 0, false
			}
			extra := min(httpErr.RetryAfter/4, 2*time.Second)
			return min(httpErr.RetryAfter+retryJitter(extra), retryMaxDelay), true
		}
		if httpErr.StatusCode == http.StatusTooManyRequests {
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

func callWithRetries(ctx context.Context, client Streamer, req llm.Request, onFirstEvent func(), onStreamEvent func(llm.Event), onRetry func(error)) ([]llm.Event, llm.Usage, error) {
	drops := 0
	totalDrops := 0
	effortCap := ""
	return callWithRetriesTracked(ctx, client, req, onFirstEvent, onStreamEvent, onRetry, nil, &drops, &totalDrops, defaultMaxConsecutiveStreamDrops, &effortCap)
}

func callWithRetriesTracked(
	ctx context.Context,
	client Streamer,
	req llm.Request,
	onFirstEvent func(),
	onStreamEvent func(llm.Event),
	onRetry func(error),
	logger Logger,
	consecutiveDrops *int,
	totalDrops *int,
	maxConsecutiveDrops int,
	degradedEffortCap *string,
) ([]llm.Event, llm.Usage, error) {
	if maxConsecutiveDrops <= 0 {
		maxConsecutiveDrops = defaultMaxConsecutiveStreamDrops
	}
	var last error
	var failedUsage llm.Usage
	origEffort := req.Effort
	steppedDownToLow := false
	for attempt := 0; attempt < 4; attempt++ {
		events, attemptUsage, err := consumeStream(ctx, client, req, onFirstEvent, onStreamEvent)
		if err == nil {
			if steppedDownToLow && degradedEffortCap != nil && *degradedEffortCap == "" {
				*degradedEffortCap = "low"
			}
			if consecutiveDrops != nil {
				*consecutiveDrops = 0
			}
			return events, failedUsage, nil
		}
		failedUsage.Add(attemptUsage)
		last = err
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return nil, failedUsage, err
			}
			return nil, failedUsage, ctx.Err()
		}
		if isEmptyOrTruncatedStreamDrop(ctx, err, attemptUsage) {
			if totalDrops != nil {
				*totalDrops++
			}
			drops := 1
			if consecutiveDrops != nil {
				*consecutiveDrops++
				drops = *consecutiveDrops
			}
			nextEffort := stepDownEffort(req.Effort)
			log(logger, "stream_drop", map[string]any{
				"attempt":           attempt + 1,
				"consecutive_drops": drops,
				"max_drops":         maxConsecutiveDrops,
				"effort":            req.Effort,
				"next_effort":       nextEffort,
				"error":             llm.SanitizeErrorText(err.Error()),
			})
			if drops >= maxConsecutiveDrops {
				return nil, failedUsage, &llm.StreamBreakerError{Drops: drops, Cause: last}
			}
			if nextEffort != req.Effort {
				if nextEffort == "low" && capEffortToLow(origEffort) == "low" && strings.ToLower(strings.TrimSpace(origEffort)) != "low" {
					steppedDownToLow = true
				}
				req.Effort = nextEffort
			}
		}
		if attempt == 3 {
			break
		}
		delay, ok := retryDelayFor(err, attempt+1)
		if !ok {
			return nil, failedUsage, err
		}
		if onRetry != nil {
			onRetry(last)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, failedUsage, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, failedUsage, last
}

func eventHasReasoningContent(ev llm.Event) bool {
	if strings.TrimSpace(ev.Text) != "" {
		return true
	}
	if ev.Reasoning == nil {
		return false
	}
	return strings.TrimSpace(ev.Reasoning.Text) != "" ||
		strings.TrimSpace(ev.Reasoning.TextDelta) != "" ||
		strings.TrimSpace(ev.Reasoning.EncryptedContent) != "" ||
		strings.TrimSpace(ev.Reasoning.Signature) != "" ||
		strings.TrimSpace(ev.Reasoning.SignatureDelta) != "" ||
		len(ev.Reasoning.Raw) > 0
}

func consumeStream(ctx context.Context, client Streamer, req llm.Request, onFirstEvent func(), onStreamEvent func(llm.Event)) ([]llm.Event, llm.Usage, error) {
	var events []llm.Event
	var usage llm.Usage
	var streamErr error
	hasText := false
	hasReasoning := false
	hasToolCall := false
	hasUsage := false
	for ev, err := range client.Stream(ctx, req) {
		if err != nil {
			streamErr = err
			break
		}
		if onFirstEvent != nil {
			onFirstEvent()
			onFirstEvent = nil
		}
		if onStreamEvent != nil {
			onStreamEvent(ev)
		}
		switch ev.Kind {
		case llm.EventTextDelta:
			if strings.TrimSpace(ev.Text) != "" {
				hasText = true
			}
		case llm.EventReasoningDelta:
			if eventHasReasoningContent(ev) {
				hasReasoning = true
			}
		case llm.EventToolCallStart:
			hasToolCall = true
		case llm.EventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
				if ev.Usage.Total() > 0 || ev.Usage.Reasoning > 0 {
					hasUsage = true
				}
			}
		}
		events = append(events, ev)
		if ev.Kind == llm.EventDone {
			if !hasText && !hasReasoning && !hasToolCall && !hasUsage {
				return nil, usage, &llm.StreamClosedError{Truncated: true, Reason: "stream returned empty response with no usage"}
			}
			return events, usage, nil
		}
	}
	if streamErr != nil {
		return nil, usage, streamErr
	}
	return nil, usage, &llm.StreamClosedError{Truncated: !hasText && !hasReasoning && !hasToolCall && !hasUsage}
}

func retryable(err error) bool {
	return llm.IsTransientError(err)
}

func assembleAssistant(events []llm.Event) (llm.Message, llm.Usage, string) {
	msg := llm.Message{Role: "assistant"}
	var usage llm.Usage
	var stopReason string
	toolIndex := map[int]int{}
	reasoningIndex := map[int]int{}
	for _, ev := range events {
		switch ev.Kind {
		case llm.EventTextDelta:
			if len(msg.Parts) > 0 && msg.Parts[len(msg.Parts)-1].Kind == llm.PartText {
				msg.Parts[len(msg.Parts)-1].Text += ev.Text
			} else if ev.Text != "" {
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartText, Text: ev.Text})
			}
		case llm.EventReasoningDelta:
			if ev.Reasoning == nil {
				continue
			}
			idx := ev.Reasoning.Index
			pos, ok := reasoningIndex[idx]
			if !ok {
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartReasoning, Reasoning: &llm.ReasoningBlock{Index: idx, Protocol: ev.Reasoning.Protocol}})
				pos = len(msg.Parts) - 1
				reasoningIndex[idx] = pos
			}
			r := msg.Parts[pos].Reasoning
			if ev.Reasoning.TextDelta != "" {
				r.Text += ev.Reasoning.TextDelta
			} else if ev.Text != "" {
				r.Text += ev.Text
			}
			r.Signature += ev.Reasoning.SignatureDelta
			if ev.Reasoning.EncryptedContent != "" {
				r.EncryptedContent = ev.Reasoning.EncryptedContent
			}
			if len(ev.Reasoning.Raw) > 0 {
				r.Raw = append(json.RawMessage(nil), ev.Reasoning.Raw...)
			}
			if ev.Reasoning.Complete {
				if ev.Reasoning.Text != "" {
					r.Text = ev.Reasoning.Text
				}
				if ev.Reasoning.Signature != "" {
					r.Signature = ev.Reasoning.Signature
				}
			}
		case llm.EventToolCallStart:
			if ev.ToolCall == nil {
				continue
			}
			tu := &llm.ToolUse{Index: ev.ToolCall.Index, ID: ev.ToolCall.ID, Name: ev.ToolCall.Name, Args: json.RawMessage{}}
			msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartToolUse, ToolUse: tu})
			toolIndex[ev.ToolCall.Index] = len(msg.Parts) - 1
		case llm.EventToolCallArgsDelta:
			if ev.ToolCall == nil {
				continue
			}
			pos, ok := toolIndex[ev.ToolCall.Index]
			if !ok {
				tu := &llm.ToolUse{Index: ev.ToolCall.Index, Args: json.RawMessage{}}
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartToolUse, ToolUse: tu})
				pos = len(msg.Parts) - 1
				toolIndex[ev.ToolCall.Index] = pos
			}
			tu := msg.Parts[pos].ToolUse
			tu.Args = append(tu.Args, ev.ToolCall.Args...)
		case llm.EventToolCallEnd:
			if ev.ToolCall == nil {
				continue
			}
			if pos, ok := toolIndex[ev.ToolCall.Index]; ok {
				tu := msg.Parts[pos].ToolUse
				if len(tu.Args) == 0 {
					tu.Args = json.RawMessage(`{}`)
				}
			}
		case llm.EventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		case llm.EventDone:
			stopReason = ev.StopReason
		}
	}
	for i := range msg.Parts {
		if msg.Parts[i].Kind == llm.PartToolUse && msg.Parts[i].ToolUse != nil && len(msg.Parts[i].ToolUse.Args) == 0 {
			msg.Parts[i].ToolUse.Args = json.RawMessage(`{}`)
		}
	}
	return msg, usage, stopReason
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
