package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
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
	Effort          string
	System          string
	Tools           []Tool
	Terminal        string
	MaxTurns        int
	MaxTokens       int
	ContextWindow   int
	ToolOutputCap   int
	Timeout         time.Duration
	IdleTimeout     time.Duration
	History         []llm.Message
	Logger          Logger
	OnFirstResponse func()
}

type Logger interface {
	Log(kind string, value any)
}

type Stats struct {
	Turns              int            `json:"turns"`
	ToolCalls          map[string]int `json:"tool_calls"`
	Submissions        int            `json:"submissions"`
	LimitReminderFired bool           `json:"limit_reminder_fired"`
	TextReminderFired  bool           `json:"text_reminder_fired"`
	Failed             bool           `json:"failed"`
}

type Result struct {
	Raw      json.RawMessage
	Usage    llm.Usage
	Messages []llm.Message
	Stats    Stats
}

func Run(ctx context.Context, client Streamer, cfg RunConfig, initial []llm.Part) (Result, error) {
	if cfg.MaxTurns == 0 {
		cfg.MaxTurns = 40
	}
	if cfg.ToolOutputCap == 0 {
		cfg.ToolOutputCap = 20000
	}
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}
	messages := append([]llm.Message(nil), cfg.History...)
	logged := len(messages)
	if len(initial) > 0 {
		messages = append(messages, llm.Message{Role: "user", Parts: append([]llm.Part(nil), initial...)})
	}
	var totalUsage llm.Usage
	stats := Stats{ToolCalls: map[string]int{}}
	resultStats := func() Stats {
		st := stats
		calls := map[string]int{}
		for k, v := range stats.ToolCalls {
			calls[k] = v
		}
		st.ToolCalls = calls
		return st
	}
	textReminderUsed := false
	limitReminderUsed := false
	limitReminderActive := false
	terminalTool := findTool(cfg.Tools, cfg.Terminal)
	if terminalTool == nil {
		return Result{}, fmt.Errorf("terminal tool %q is not defined", cfg.Terminal)
	}
	for turn := 1; ; turn++ {
		if turn > cfg.MaxTurns {
			return Result{Usage: totalUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached turn limit without calling %s", cfg.Terminal)
		}
		if cfg.MaxTokens > 0 && totalUsage.Total() >= cfg.MaxTokens && !limitReminderActive {
			return Result{Usage: totalUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("agent reached token limit without calling %s", cfg.Terminal)
		}
		req := llm.Request{
			Model:       cfg.Model,
			System:      cfg.System,
			Messages:    append([]llm.Message(nil), messages...),
			Tools:       toolDefs(cfg.Tools),
			Effort:      cfg.Effort,
			IdleTimeout: cfg.IdleTimeout,
		}
		log(cfg.Logger, "request", map[string]any{"turn": turn, "new_messages": messages[logged:], "usage": totalUsage})
		logged = len(messages)
		stats.Turns = turn
		events, err := callWithRetries(ctx, client, req)
		if err != nil {
			return Result{Usage: totalUsage, Messages: messages, Stats: resultStats()}, err
		}
		if cfg.OnFirstResponse != nil {
			cfg.OnFirstResponse()
			cfg.OnFirstResponse = nil
		}
		assistant, usage := assembleAssistant(events)
		totalUsage.Add(usage)
		lastPromptTokens := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
		log(cfg.Logger, "stream_result", map[string]any{"turn": turn, "assistant": assistant, "usage": usage})
		messages = append(messages, assistant)
		if limitReminderActive {
			limitReminderActive = false
		}
		calls := toolUses(assistant)
		if len(calls) == 0 {
			if textReminderUsed {
				return Result{Usage: totalUsage, Messages: messages, Stats: resultStats()}, fmt.Errorf("model replied with plain text twice without calling %s", cfg.Terminal)
			}
			textReminderUsed = true
			stats.TextReminderFired = true
			messages = append(messages, llm.TextMessage("user", fmt.Sprintf("Call %s now to finish. Plain text replies are not read.", cfg.Terminal)))
			continue
		}
		for _, call := range calls {
			stats.ToolCalls[call.Name]++
		}
		terminal, terminalIndex := findTerminalCall(calls, cfg.Terminal)
		if terminal != nil {
			if err := validateAgainstSchema(terminal.Args, terminalTool.Schema()); err != nil {
				results := make([]llm.Part, len(calls))
				for i, call := range calls {
					content := fmt.Sprintf("invalid %s arguments: %v", cfg.Terminal, err)
					if i != terminalIndex {
						content = "not executed because the terminal call arguments were invalid"
					}
					results[i] = toolResultPart(*call, content, true)
				}
				messages = append(messages, llm.Message{Role: "user", Parts: results})
				continue
			}
			resultParts := make([]llm.Part, len(calls))
			for i, call := range calls {
				content := `{"status":"submitted"}`
				if i != terminalIndex {
					content = "not executed because the terminal call ended the task"
				}
				resultParts[i] = toolResultPart(*call, content, false)
			}
			messages = append(messages, llm.Message{Role: "user", Parts: resultParts})
			log(cfg.Logger, "terminal", map[string]any{"turn": turn, "arguments": json.RawMessage(terminal.Args)})
			stats.Submissions++
			return Result{Raw: append(json.RawMessage(nil), terminal.Args...), Usage: totalUsage, Messages: messages, Stats: resultStats()}, nil
		}
		results := executeCalls(ctx, cfg, calls)
		messages = append(messages, llm.Message{Role: "user", Parts: results})
		turnsLeft := cfg.MaxTurns - turn
		tokenNear := cfg.MaxTokens > 0 && float64(totalUsage.Total()) >= 0.9*float64(cfg.MaxTokens)
		contextNear := cfg.ContextWindow > 0 && float64(lastPromptTokens) >= 0.9*float64(cfg.ContextWindow)
		if !limitReminderUsed && (turnsLeft <= 2 || tokenNear || contextNear) {
			limitReminderUsed = true
			stats.LimitReminderFired = true
			limitReminderActive = true
			messages = append(messages, llm.TextMessage("user", fmt.Sprintf("You are close to the limit for this task. Stop investigating and call %s now with what you have.", cfg.Terminal)))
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

func findTerminalCall(calls []*llm.ToolUse, terminal string) (*llm.ToolUse, int) {
	for i, call := range calls {
		if call.Name == terminal {
			return call, i
		}
	}
	return nil, -1
}

func executeCalls(ctx context.Context, cfg RunConfig, calls []*llm.ToolUse) []llm.Part {
	results := make([]llm.Part, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		i, call := i, call
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = executeOne(ctx, cfg, call)
		}()
	}
	wg.Wait()
	return results
}

func executeOne(ctx context.Context, cfg RunConfig, call *llm.ToolUse) (part llm.Part) {
	terminalNames := map[string]bool{"submit_findings": true, "submit_verdicts": true}
	if terminalNames[call.Name] && call.Name != cfg.Terminal {
		return toolResultPart(*call, fmt.Sprintf("This task must finish with %s; %s is not available in this task.", cfg.Terminal, call.Name), true)
	}
	tool := findTool(cfg.Tools, call.Name)
	if tool == nil {
		return toolResultPart(*call, "unknown tool: "+call.Name, true)
	}
	defer func() {
		if r := recover(); r != nil {
			part = toolResultPart(*call, fmt.Sprintf("tool panic: %v", r), true)
		}
	}()
	if err := validateAgainstSchema(call.Args, tool.Schema()); err != nil {
		return toolResultPart(*call, fmt.Sprintf("invalid arguments: %v", err), true)
	}
	out, err := tool.Call(ctx, call.Args)
	if err != nil {
		return toolResultPart(*call, err.Error(), true)
	}
	if len(out) > cfg.ToolOutputCap {
		end := cfg.ToolOutputCap
		for end > 0 && !utf8.ValidString(out[:end]) {
			end--
		}
		out = out[:end] + "\n[output truncated]\n"
	}
	return toolResultPart(*call, out, false)
}

func toolResultPart(call llm.ToolUse, content string, isError bool) llm.Part {
	return llm.Part{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: call.ID, Content: content, IsError: isError}}
}

func callWithRetries(ctx context.Context, client Streamer, req llm.Request) ([]llm.Event, error) {
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<uint(attempt-1)) * 2 * time.Second
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		events, err := consumeStream(ctx, client, req)
		if err == nil {
			return events, nil
		}
		last = err
		if !retryable(err) {
			return nil, err
		}
	}
	return nil, last
}

func consumeStream(ctx context.Context, client Streamer, req llm.Request) ([]llm.Event, error) {
	var events []llm.Event
	var streamErr error
	for ev, err := range client.Stream(ctx, req) {
		if err != nil {
			streamErr = err
			break
		}
		events = append(events, ev)
		if ev.Kind == llm.EventDone {
			return events, nil
		}
	}
	if streamErr != nil {
		return nil, streamErr
	}
	return nil, &llm.StreamClosedError{}
}

func retryable(err error) bool {
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Retryable()
	}
	var closed *llm.StreamClosedError
	return errors.As(err, &closed)
}

func assembleAssistant(events []llm.Event) (llm.Message, llm.Usage) {
	msg := llm.Message{Role: "assistant"}
	var usage llm.Usage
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
		}
	}
	for i := range msg.Parts {
		if msg.Parts[i].Kind == llm.PartToolUse && msg.Parts[i].ToolUse != nil && len(msg.Parts[i].ToolUse.Args) == 0 {
			msg.Parts[i].ToolUse.Args = json.RawMessage(`{}`)
		}
	}
	return msg, usage
}

func log(logger Logger, kind string, value any) {
	if logger != nil {
		logger.Log(kind, value)
	}
}
