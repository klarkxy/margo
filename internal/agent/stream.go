package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

var emptyStream = &llm.StreamClosedError{Truncated: true, Err: errors.New("empty response without usage")}

type retryInfo struct {
	attempt                             int
	start, firstOutput, lastOutput      time.Time
	elapsed, delay                      time.Duration
	textBytes, reasoningBytes, argBytes int
}

func (r *retryInfo) observe(next func(llm.Event)) func(llm.Event) {
	return func(ev llm.Event) {
		// Measure received deltas only. Final snapshots can repeat the
		// entire block. Usage events and keepalives aren't output.
		output := false
		switch ev.Kind {
		case llm.EventTextDelta:
			r.textBytes += len(ev.Text)
			output = ev.Text != ""
		case llm.EventReasoningDelta:
			delta := ev.Text
			if block := ev.Reasoning; block != nil {
				output = block.SignatureDelta != "" || block.EncryptedContent != ""
				if block.Complete {
					output = output || block.Text != "" || block.Signature != ""
					delta = ""
				} else if block.TextDelta != "" {
					delta = block.TextDelta
				}
			}
			r.reasoningBytes += len(delta)
			output = output || delta != ""
		case llm.EventToolCallStart:
			c := ev.ToolCall
			output = c != nil && (c.ID != "" || c.Name != "" || c.Args != "")
		case llm.EventToolCallArgsDelta:
			if ev.ToolCall != nil && ev.ToolCall.Args != "" {
				r.argBytes += len(ev.ToolCall.Args)
				output = true
			}
		}
		if output {
			r.lastOutput = time.Now()
			if r.firstOutput.IsZero() {
				r.firstOutput = r.lastOutput
			}
		}
		if next != nil {
			next(ev)
		}
	}
}

// Log timing and typed signals only. Never copy provider text, prompts or
// partial model output from a failed attempt into the retry record.
func (r retryInfo) fields(turn int, err error) map[string]any {
	reason := fmt.Sprintf("%T", err)
	if err == emptyStream {
		reason = "empty_stream"
	}
	fields := map[string]any{"turn": turn, "reason": reason, "attempt": r.attempt,
		"elapsed_ms": r.elapsed.Milliseconds(), "delay_ms": r.delay.Milliseconds()}
	if !r.firstOutput.IsZero() {
		fields["first_output_ms"] = r.firstOutput.Sub(r.start).Milliseconds()
		fields["last_output_ms"] = r.lastOutput.Sub(r.start).Milliseconds()
		fields["text_delta_bytes"] = r.textBytes
		fields["reasoning_delta_bytes"] = r.reasoningBytes
		fields["argument_delta_bytes"] = r.argBytes
	}
	var idle *llm.StreamIdleError
	if errors.As(err, &idle) && idle.BeforeHeaders {
		fields["before_headers"] = true
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) {
		fields["http_status"] = httpErr.StatusCode
	}
	return fields
}

type streamReply struct {
	message    llm.Message
	usage      llm.Usage
	stopReason string
}

type reasoningDelta struct {
	block     *llm.ReasoningBlock
	text      strings.Builder
	signature strings.Builder
}

// Accumulate one attempt directly into its history message. Deltas may be
// interleaved by index. Failed attempts contribute usage but no history.
func consumeStream(ctx context.Context, client Streamer, req llm.Request, onFirstEvent func(), onStreamEvent func(llm.Event)) (streamReply, error) {
	var reply streamReply
	msg := &reply.message
	msg.Role = "assistant"
	var text strings.Builder
	activeTextPart := -1
	textByMsgID := make(map[string]int)
	textByIdx := make(map[int]int)
	namedTextParts := make(map[int]struct{})
	tools := make(map[int]*llm.ToolUse)
	reasoning := make(map[int]*reasoningDelta)
	for ev, err := range client.Stream(ctx, req) {
		if err != nil {
			return streamReply{usage: reply.usage}, err
		}
		if onFirstEvent != nil && isMeaningfulStreamProgress(ev) {
			onFirstEvent()
			onFirstEvent = nil
		}
		if onStreamEvent != nil {
			onStreamEvent(ev)
		}
		switch ev.Kind {
		case llm.EventTextDelta:
			applyTextMeta := func(partIdx int) {
				p := &msg.Parts[partIdx]
				if ev.Phase != "" && p.Phase == "" {
					p.Phase = ev.Phase
				}
				if ev.PhaseModel != "" && p.PhaseModel == "" {
					p.PhaseModel = ev.PhaseModel
				}
				if ev.PhaseProto != "" && p.PhaseProto == "" {
					p.PhaseProto = ev.PhaseProto
				}
				if ev.HasIndex && !p.HasIndex {
					p.Index = ev.Index
					p.HasIndex = true
					textByIdx[ev.Index] = partIdx
				} else if ev.Index > 0 && p.Index == 0 {
					p.Index = ev.Index
					p.HasIndex = true
					textByIdx[ev.Index] = partIdx
				}
			}
			if ev.Text == "" {
				if ev.Phase != "" || ev.HasIndex || ev.Index > 0 {
					target := -1
					if ev.MessageID != "" {
						if idx, ok := textByMsgID[ev.MessageID]; ok {
							target = idx
						}
					}
					if target < 0 && ev.HasIndex {
						if idx, ok := textByIdx[ev.Index]; ok {
							if _, named := namedTextParts[idx]; ev.MessageID == "" || !named {
								target = idx
							}
						}
					}
					if target < 0 {
						for i := len(msg.Parts) - 1; i >= 0; i-- {
							if msg.Parts[i].Kind == llm.PartText {
								if _, named := namedTextParts[i]; ev.MessageID == "" || !named {
									target = i
									break
								}
							}
						}
					}
					if target >= 0 {
						if ev.MessageID != "" {
							if _, named := namedTextParts[target]; !named {
								textByMsgID[ev.MessageID] = target
								namedTextParts[target] = struct{}{}
							}
						}
						applyTextMeta(target)
					}
				}
				continue
			}
			target := -1
			if ev.MessageID != "" {
				if idx, ok := textByMsgID[ev.MessageID]; ok {
					target = idx
				} else if ev.HasIndex {
					if idx, ok := textByIdx[ev.Index]; ok {
						if _, named := namedTextParts[idx]; !named {
							target = idx
							textByMsgID[ev.MessageID] = idx
							namedTextParts[idx] = struct{}{}
						}
					}
				}
			} else if len(msg.Parts) > 0 && msg.Parts[len(msg.Parts)-1].Kind == llm.PartText {
				last := &msg.Parts[len(msg.Parts)-1]
				sameIdx := !ev.HasIndex || !last.HasIndex || last.Index == ev.Index
				samePhase := ev.Phase == "" || last.Phase == "" || last.Phase == ev.Phase
				if sameIdx && samePhase {
					target = len(msg.Parts) - 1
				}
			}
			if target < 0 {
				target = len(msg.Parts)
				msg.Parts = append(msg.Parts, llm.Part{
					Kind:       llm.PartText,
					Index:      ev.Index,
					HasIndex:   ev.HasIndex || ev.Index > 0,
					Phase:      ev.Phase,
					PhaseModel: ev.PhaseModel,
					PhaseProto: ev.PhaseProto,
				})
				if ev.MessageID != "" {
					textByMsgID[ev.MessageID] = target
					namedTextParts[target] = struct{}{}
				}
				if ev.HasIndex || ev.Index > 0 {
					textByIdx[ev.Index] = target
				}
			} else {
				applyTextMeta(target)
			}
			if target == activeTextPart {
				text.WriteString(ev.Text)
				msg.Parts[target].Text = text.String()
			} else if target == len(msg.Parts)-1 {
				text.Reset()
				text.WriteString(msg.Parts[target].Text)
				text.WriteString(ev.Text)
				msg.Parts[target].Text = text.String()
				activeTextPart = target
			} else {
				msg.Parts[target].Text += ev.Text
			}
		case llm.EventReasoningDelta:
			r := ev.Reasoning
			if r == nil {
				continue
			}
			d := reasoning[r.Index]
			if d == nil {
				d = &reasoningDelta{block: &llm.ReasoningBlock{Index: r.Index, Protocol: r.Protocol, Model: r.Model}}
				reasoning[r.Index] = d
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartReasoning, Reasoning: d.block})
			} else if r.Model != "" && d.block.Model == "" {
				d.block.Model = r.Model
			}
			if r.Complete && r.Text != "" {
				d.text.Reset()
				d.text.WriteString(r.Text)
			} else if r.TextDelta != "" {
				d.text.WriteString(r.TextDelta)
			} else {
				d.text.WriteString(ev.Text)
			}
			if r.Complete && r.Signature != "" {
				d.signature.Reset()
				d.signature.WriteString(r.Signature)
			} else {
				d.signature.WriteString(r.SignatureDelta)
			}
			if r.EncryptedContent != "" {
				d.block.EncryptedContent = r.EncryptedContent
			}
			if len(r.Raw) > 0 {
				d.block.Raw = bytes.Clone(r.Raw)
			}
		case llm.EventToolCallStart, llm.EventToolCallArgsDelta:
			c := ev.ToolCall
			if c == nil {
				continue
			}
			call := tools[c.Index]
			if call == nil {
				call = &llm.ToolUse{Index: c.Index}
				tools[c.Index] = call
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartToolUse, ToolUse: call})
			}
			if ev.Kind == llm.EventToolCallStart {
				call.ID, call.Name = c.ID, c.Name
			} else {
				call.Args = append(call.Args, c.Args...)
			}
		case llm.EventToolCallEnd:
			if c := ev.ToolCall; c != nil {
				// A later block may reuse this index. Keep the completed
				// call in the message and stop routing deltas to it.
				if call := tools[c.Index]; call != nil {
					if c.Args != "" {
						call.Args = append(call.Args[:0], c.Args...)
					} else if len(call.Args) == 0 {
						call.Args = json.RawMessage(`{}`)
					}
				}
				delete(tools, c.Index)
			}
		case llm.EventUsage:
			if ev.Usage != nil {
				reply.usage.Add(*ev.Usage)
			}
		case llm.EventDone:
			// A gateway timeout may emit [DONE] alone or after reasoning
			// deltas. Appending an empty reply and a formatting correction
			// would disable tools even though the model never answered.
			if ev.StopReason == "stop" && reply.usage == (llm.Usage{}) && !hasAnswer(msg.Parts) {
				return streamReply{}, emptyStream
			}
			llm.ObserveStreamResult(ctx, nil)
			for _, d := range reasoning {
				d.block.Text = d.text.String()
				d.block.Signature = d.signature.String()
			}
			for _, call := range tools {
				if len(call.Args) == 0 {
					call.Args = json.RawMessage(`{}`)
				}
			}
			reply.stopReason = ev.StopReason
			return reply, nil
		}
	}
	return streamReply{usage: reply.usage}, &llm.StreamClosedError{}
}

func hasAnswer(parts []llm.Part) bool {
	return slices.ContainsFunc(parts, func(p llm.Part) bool {
		return p.Kind == llm.PartToolUse || p.Kind == llm.PartText && strings.TrimSpace(p.Text) != ""
	})
}

// isMeaningfulStreamProgress reports whether ev represents real post-prefill
// stream progress rather than an empty metadata-only frame.
func isMeaningfulStreamProgress(ev llm.Event) bool {
	switch ev.Kind {
	case llm.EventTextDelta:
		return ev.Text != ""
	case llm.EventReasoningDelta:
		if ev.Text != "" {
			return true
		}
		if r := ev.Reasoning; r != nil {
			return r.TextDelta != "" || r.Text != "" || r.SignatureDelta != "" || r.Signature != "" || r.EncryptedContent != ""
		}
		return false
	case llm.EventToolCallStart, llm.EventToolCallArgsDelta, llm.EventToolCallEnd:
		return ev.ToolCall != nil
	case llm.EventUsage:
		return ev.Usage != nil && (*ev.Usage != (llm.Usage{}))
	case llm.EventDone:
		return true
	default:
		return false
	}
}

// Malformed arguments can make the entire JSONL record unencodable. Keep
// tool identity and usage without changing what gets validated or executed.
func loggableAssistant(msg llm.Message) llm.Message {
	cloned := false
	for i, p := range msg.Parts {
		if call := p.ToolUse; call != nil && !json.Valid(call.Args) {
			if !cloned {
				msg.Parts = slices.Clone(msg.Parts)
				cloned = true
			}
			safe := *call
			safe.Args = json.RawMessage(`{}`)
			msg.Parts[i].ToolUse = &safe
		}
	}
	return msg
}
