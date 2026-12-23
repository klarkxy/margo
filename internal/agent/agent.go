package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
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

type RunConfig struct {
	Model           string
	CheckpointModel string
	Effort          string
	SessionID       string
	System          string
	Tools           []Tool
	ToolChoice      string
	Finish          func(text string) (json.RawMessage, error)
	RetryFinish     func(json.RawMessage) error
	MaxTurns        int
	MaxTokens       int
	ContextWindow   int
	ToolOutputCap   int
	IdleTimeout     time.Duration
	History         []llm.Message
	Resume          *TurnCheckpoint
	OnCheckpoint    func(TurnCheckpoint)
	Logger          Logger
	OnFirstResponse func()
	OnReadPage      func(ReadPage)
	OnLiveEvent     func(LiveEvent)
	onInlineRead    func(int, string, string, ReadPage)
}

const maxFormatRetries = 2

type Logger interface {
	Log(kind string, value any)
}

type Stats struct {
	Turns              int            `json:"turns"`
	ToolCalls          map[string]int `json:"tool_calls"`
	LimitReminderFired bool           `json:"limit_reminder_fired"`
	FormatRetries      int            `json:"format_retries"`
	Failed             bool           `json:"failed"`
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

func Run(ctx context.Context, client Streamer, cfg RunConfig, initial []llm.Part) (Result, error) {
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
	var inlineReads []InlineRead
	var deltaUsage llm.Usage
	var priorUsage llm.Usage
	stats := Stats{ToolCalls: map[string]int{}}
	limitReminderUsed := false
	limitReminderActive := false
	startTurn := 1

	if cfg.Resume.ValidFor(cpModel, baseHistoryLen) {
		messages = CloneMessagesWithCacheMarks(cfg.Resume.Messages, cfg.Resume.CacheMarks)
		inlineReads = slices.Clone(cfg.Resume.InlineReads)
		priorUsage = cfg.Resume.PriorUsage
		stats.Turns = cfg.Resume.CompletedTurns
		for k, v := range cfg.Resume.ToolCalls {
			stats.ToolCalls[k] = v
		}
		stats.LimitReminderFired = cfg.Resume.LimitReminderFired
		stats.FormatRetries = cfg.Resume.FormatRetries
		limitReminderUsed = cfg.Resume.LimitReminderUsed
		limitReminderActive = cfg.Resume.LimitReminderActive
		startTurn = cfg.Resume.CompletedTurns + 1
	} else {
		messages = append([]llm.Message(nil), cfg.History...)
		if len(initial) > 0 {
			messages = append(messages, llm.Message{Role: "user", Parts: append([]llm.Part(nil), initial...)})
		}
	}

	if cfg.OnCheckpoint != nil {
		cfg.onInlineRead = func(index int, id, text string, page ReadPage) {
			inlineReads = append(inlineReads, InlineRead{Message: len(messages), Part: index, CallID: id, Digest: sha256.Sum256([]byte(text)), Page: page})
		}
	}
	logged := len(messages)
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
			limitReminderUsed,
			limitReminderActive,
		)
		cp.InlineReads = slices.Clone(inlineReads)
		cfg.OnCheckpoint(cp)
	}

	var slowest time.Duration
	for turn := startTurn; ; turn++ {
		if turn > cfg.MaxTurns {
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached turn limit without a final reply")
		}
		cum := cumulativeUsage()
		if cfg.MaxTokens > 0 && cum.Total() >= cfg.MaxTokens && !limitReminderActive {
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached token limit without a final reply")
		}
		turnToolChoice := cfg.ToolChoice
		if limitReminderActive || stats.FormatRetries > 0 || (cfg.MaxTurns > 0 && turn == cfg.MaxTurns) {
			turnToolChoice = llm.ToolChoiceNone
		}
		req := llm.Request{
			Model:       cfg.Model,
			System:      cfg.System,
			Messages:    append([]llm.Message(nil), messages...),
			Tools:       toolDefs(cfg.Tools),
			ToolChoice:  turnToolChoice,
			Effort:      cfg.Effort,
			SessionID:   cfg.SessionID,
			IdleTimeout: cfg.IdleTimeout,
		}
		log(cfg.Logger, "request", map[string]any{"turn": turn, "new_messages": messages[logged:], "usage": cum})
		emitLive(cfg.OnLiveEvent, LiveEvent{Kind: LiveEventTurnStart, Turn: turn})
		logged = len(messages)
		stats.Turns = turn
		reqStart := time.Now()
		var firstRespOnce sync.Once
		fireFirstResp := func() {
			if cfg.OnFirstResponse != nil {
				firstRespOnce.Do(func() {
					cfg.OnFirstResponse()
					cfg.OnFirstResponse = nil
				})
			}
		}
		var onStreamEvent func(llm.Event)
		if cfg.OnLiveEvent != nil {
			currentTurn := turn
			onStreamEvent = func(ev llm.Event) {
				switch ev.Kind {
				case llm.EventReasoningDelta:
					if ev.Reasoning != nil && ev.Reasoning.Text != "" {
						cfg.OnLiveEvent(LiveEvent{Kind: LiveEventReasoningDelta, Turn: currentTurn, Text: ev.Reasoning.Text})
					}
				case llm.EventTextDelta:
					if ev.Text != "" {
						cfg.OnLiveEvent(LiveEvent{Kind: LiveEventTextDelta, Turn: currentTurn, Text: ev.Text})
					}
				}
			}
		}
		events, retryUsage, err := callWithRetries(ctx, client, req, fireFirstResp, onStreamEvent)
		deltaUsage.Add(retryUsage)
		if elapsed := time.Since(reqStart); elapsed > slowest {
			slowest = elapsed
		}
		if err != nil {
			return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, err
		}
		fireFirstResp()
		assistant, usage, stopReason := assembleAssistant(events)
		deltaUsage.Add(usage)
		lastPromptTokens := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
		calls := toolUses(assistant)
		for i, call := range calls {
			if call.Name == "run_code" {
				original := *call
				calls[i] = &original
				call.Args = json.RawMessage(`{}`)
			}
		}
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
				return Result{Text: text, Raw: append(json.RawMessage(nil), raw...), Usage: deltaUsage, Messages: messages, Stats: resultStats()}, nil
			}
			if stats.FormatRetries >= maxFormatRetries {
				return Result{Usage: deltaUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("final reply unusable after %d retries: %v", maxFormatRetries, finishErr)
			}
			stats.FormatRetries++
			messages = append(messages, llm.TextMessage("user", feedback))
			emitCheckpoint(turn)
			continue
		}
		for _, call := range calls {
			stats.ToolCalls[call.Name]++
		}
		results := executeCallsForTurn(ctx, cfg, turn, messages, calls)
		messages = append(messages, llm.Message{Role: "user", Parts: results})
		turnsLeft := cfg.MaxTurns - turn
		cumAfter := cumulativeUsage()
		tokenNear := cfg.MaxTokens > 0 && float64(cumAfter.Total()) >= 0.9*float64(cfg.MaxTokens)
		contextNear := cfg.ContextWindow > 0 && float64(lastPromptTokens) >= 0.9*float64(cfg.ContextWindow)
		timeNear := false
		if hasDeadline {
			timeNear = time.Until(deadline) <= max(totalTime/5, 2*slowest)
		}
		if !limitReminderUsed && (turnsLeft <= 2 || tokenNear || contextNear || timeNear) {
			limitReminderUsed = true
			stats.LimitReminderFired = true
			limitReminderActive = true
			messages = append(messages, llm.TextMessage("user", "You are close to the limit for this task. Stop investigating and give your final reply now, in the format your task asks for."))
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

func executeCalls(ctx context.Context, cfg RunConfig, messages []llm.Message, calls []*llm.ToolUse) []llm.Part {
	return executeCallsForTurn(ctx, cfg, 0, messages, calls)
}

func executeCallsForTurn(ctx context.Context, cfg RunConfig, turn int, messages []llm.Message, calls []*llm.ToolUse) []llm.Part {
	budget := ptcBudget{remaining: ptcRoundLimit}
	priorReads := collectContextReads(messages)
	results := make([]llm.Part, len(calls))
	ctx = readlimit.WithLimit(ctx, maxParallelToolCalls)
	scheduleCalls(cfg.Tools, calls, func(i int) {
		call := calls[i]
		if err := ctx.Err(); err != nil {
			results[i] = toolResultPart(*call, err.Error(), true)
			return
		}
		var started time.Time
		var summary string
		if cfg.OnLiveEvent != nil {
			started = time.Now()
			summary = summarizeToolArgs(call.Name, call.Args)
			cfg.OnLiveEvent(LiveEvent{
				Kind:        LiveEventToolStart,
				Turn:        turn,
				ToolID:      call.ID,
				Tool:        call.Name,
				ArgsSummary: summary,
			})
		}
		if call.Name == "run_code" {
			results[i] = cfg.executePTC(ctx, call, i, &budget)
		} else {
			results[i] = executeOne(ctx, cfg, call)
		}
		if cfg.OnLiveEvent != nil {
			isErr := results[i].ToolResult != nil && results[i].ToolResult.IsError
			errText := ""
			if isErr {
				errText = truncateRunes(llm.SanitizeErrorText(results[i].ToolResult.Content), 160)
			}
			cfg.OnLiveEvent(LiveEvent{
				Kind:        LiveEventToolDone,
				Turn:        turn,
				ToolID:      call.ID,
				Tool:        call.Name,
				ArgsSummary: summary,
				DurationMs:  time.Since(started).Milliseconds(),
				IsError:     isErr,
				Error:       errText,
			})
		}
	})
	for i, call := range calls {
		if results[i].ToolResult != nil && !results[i].ToolResult.IsError {
			results[i].ToolResult.Content, priorReads = dedupAndRecordCallResult(call, results[i].ToolResult.Content, priorReads)
		}
	}
	return results
}

func executeOne(ctx context.Context, cfg RunConfig, call *llm.ToolUse) (part llm.Part) {
	tool := findTool(cfg.Tools, call.Name)
	if tool == nil {
		return toolResultPart(*call, "unknown tool: "+call.Name, true)
	}
	defer func() {
		if r := recover(); r != nil {
			part = toolResultPart(*call, fmt.Sprintf("tool panic: %v", r), true)
		}
	}()
	if err := structured.Validate(call.Args, tool.Schema()); err != nil {
		return toolResultPart(*call, fmt.Sprintf("invalid arguments: %v", err), true)
	}
	if call.Name != "read_files" && call.Name != "run_code" {
		release, err := readlimit.Acquire(ctx)
		if err != nil {
			return toolResultPart(*call, err.Error(), true)
		}
		ctx, release = readlimit.Bind(ctx, release)
		defer release()
	}
	started := time.Now()
	var page ReadPage
	var out string
	var err error
	if store, ok := tool.(*OutputStore); ok {
		out, err = store.readPage(ctx, call.Args, cfg.outputLimit(), &page)
	} else {
		out, err = tool.Call(ctx, call.Args)
	}
	perf.JobFrom(ctx).AddTool(time.Since(started))
	if err != nil {
		return toolResultPart(*call, err.Error(), true)
	}
	if err := ctx.Err(); err != nil {
		return toolResultPart(*call, err.Error(), true)
	}
	if cfg.OnReadPage != nil && len(page.Windows) > 0 {
		cfg.OnReadPage(page)
	}
	return modelOutput(ctx, cfg, call, out)
}

func toolResultPart(call llm.ToolUse, content string, isError bool) llm.Part {
	if isError && len(content) > ModelOutputCap {
		content = llm.SanitizeErrorText(content)
	}
	return llm.Part{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: call.ID, Content: content, IsError: isError}}
}

var retryBaseDelay = 2 * time.Second

func callWithRetries(ctx context.Context, client Streamer, req llm.Request, onFirstEvent func(), onStreamEvent func(llm.Event)) ([]llm.Event, llm.Usage, error) {
	var last error
	var failedUsage llm.Usage
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<uint(attempt-1)) * retryBaseDelay
			select {
			case <-ctx.Done():
				return nil, failedUsage, ctx.Err()
			case <-time.After(delay):
			}
		}
		events, attemptUsage, err := consumeStream(ctx, client, req, onFirstEvent, onStreamEvent)
		if err == nil {
			return events, failedUsage, nil
		}
		failedUsage.Add(attemptUsage)
		last = err
		if !retryable(err) {
			return nil, failedUsage, err
		}
	}
	return nil, failedUsage, last
}

func consumeStream(ctx context.Context, client Streamer, req llm.Request, onFirstEvent func(), onStreamEvent func(llm.Event)) ([]llm.Event, llm.Usage, error) {
	var events []llm.Event
	var usage llm.Usage
	var streamErr error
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
		if ev.Kind == llm.EventUsage && ev.Usage != nil {
			usage.Add(*ev.Usage)
		}
		events = append(events, ev)
		if ev.Kind == llm.EventDone {
			return events, usage, nil
		}
	}
	if streamErr != nil {
		return nil, usage, streamErr
	}
	return nil, usage, &llm.StreamClosedError{}
}

func retryable(err error) bool {
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Retryable()
	}
	var transportErr *llm.TransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var idle *llm.StreamIdleError
	if errors.As(err, &idle) {
		return true
	}
	var closed *llm.StreamClosedError
	return errors.As(err, &closed)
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
