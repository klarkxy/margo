package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// A receipt must refer to the latest overlapping window, with exactly the
// same path, side, original range and total line count used by deduplication.
func receiptSource(reads []contextReadWindow, tool, path, body string, first, last int) (contextReadWindow, bool) {
	for i := len(reads) - 1; i >= 0; i-- {
		w := reads[i]
		if w.tool != tool || w.first > last || w.last < first || !strings.HasPrefix(body, dedupReceiptPrefix+" "+w.prefix+" lines ") || !headerMatchesCall(tool, path, w.prefix) {
			continue
		}
		return w, w.first <= first && last <= w.last && body == w.receipt(first, last)
	}
	return contextReadWindow{}, false
}

// RebaseReadReceipts runs on the private message slice of a new survey
// handoff. Never reread disk or grant the worker the survey's entire range.
// If the original source cannot be proven, restart without seeding evidence.
func RebaseReadReceipts(old, next *TurnCheckpoint) bool {
	// Most workers do not have receipts. Avoid parsing both survey
	// transcripts in that case, especially for a large parallel fan-out.
	tail := next.Messages[next.BaseHistoryLen:]
	if !slices.ContainsFunc(tail, func(msg llm.Message) bool {
		return slices.ContainsFunc(msg.Parts, func(part llm.Part) bool {
			return part.ToolResult != nil && !part.ToolResult.IsError && strings.Contains(part.ToolResult.Content, dedupReceiptPrefix)
		})
	}) {
		return true
	}
	// Maintain both indexes in delivery order, including earlier results
	// in this turn and earlier sections of the same read_files result.
	reads := receiptHistory{
		before: collectContextReads(old.Messages[:old.BaseHistoryLen]),
		after:  collectContextReads(next.Messages[:next.BaseHistoryLen]),
	}
	calls := make(map[string]*llm.ToolUse)
	for i, msg := range tail {
		for j, part := range msg.Parts {
			if call := part.ToolUse; call != nil {
				calls[call.ID] = call
			}
			result := part.ToolResult
			if result == nil || result.IsError {
				continue
			}
			call := calls[result.ToolUseID]
			if call == nil {
				if strings.Contains(result.Content, dedupReceiptPrefix) {
					return false
				}
				continue
			}
			if !isSingleDedupReadTool(call.Name) && call.Name != "read_files" {
				continue
			}
			content, ok := reads.rebaseResult(call, result.Content)
			if !ok {
				return false
			}
			if content != result.Content {
				cloned := *result
				cloned.Content = content
				target := &next.Messages[next.BaseHistoryLen+i]
				target.Parts = slices.Clone(target.Parts)
				target.Parts[j].ToolResult = &cloned
			}
		}
	}
	return true
}

type receiptHistory struct {
	before, after []contextReadWindow
}

func (r *receiptHistory) restore(tool, path string, outline bool, section string) (string, bool) {
	if !IsDedupReceipt(section) {
		if w, ok := extractReadWindow(tool, path, outline, section); ok {
			r.before = append(r.before, w)
			r.after = append(r.after, w)
		}
		return section, true
	}
	first, last, ok := parseDedupReceiptSpan(section)
	if !ok || outline {
		return "", false
	}
	old, ok := receiptSource(r.before, tool, path, section, first, last)
	if !ok {
		return "", false
	}
	if current, ok := receiptSource(r.after, tool, path, section, first, last); ok && current.content == old.content {
		return section, true
	}
	excerpt, ok := old.numberedExcerpt(first, last)
	if w, valid := extractReadWindow(tool, path, false, excerpt); ok && valid {
		r.after = append(r.after, w)
	}
	return excerpt, ok
}

func (r *receiptHistory) rebaseResult(call *llm.ToolUse, content string) (string, bool) {
	// Malformed or compacted results cannot seed a later receipt. They
	// need no rewriting themselves unless they contain a receipt.
	unparsed := func() (string, bool) { return content, !strings.Contains(content, dedupReceiptPrefix) }
	if call.Name != "read_files" {
		args, ok := parseReadCallArgs(call.Args)
		if !ok {
			return unparsed()
		}
		return r.restore(call.Name, args.Path, args.Outline, content)
	}
	args, ok := parseBatchReadCallArgs(call.Args)
	if !ok {
		return unparsed()
	}
	parts, ok := splitBatchReadSections(content, len(args.Files))
	if !ok {
		return unparsed()
	}
	var out strings.Builder
	for i, part := range parts {
		item := args.Files[i]
		body, ok := r.restore(effectiveReadToolName(item.Base), item.Path, item.Outline, part)
		if !ok {
			return "", false
		}
		fmt.Fprintf(&out, "=== [%d/%d] ===\n%s", i+1, len(parts), body)
	}
	return out.String(), true
}

func (w contextReadWindow) numberedExcerpt(first, last int) (string, bool) {
	var out strings.Builder
	fmt.Fprintf(&out, "%s (lines %d-%d of %d)\n", w.prefix, first, last, w.total)
	want := w.first
	for line := range strings.Lines(w.content) {
		if strings.HasPrefix(line, "[dependency fallback:") {
			break
		}
		if !strings.HasPrefix(line, fmt.Sprintf("%5d  ", want)) || !strings.HasSuffix(line, "\n") {
			if want != w.first {
				break
			}
			switch {
			case strings.HasPrefix(line, "[adjusted:"), strings.HasPrefix(line, w.prefix+" (lines "):
				// The excerpt already has its own narrowed header.
			case IsDependencySourceNote(line) && strings.HasSuffix(line, "]\n"):
				out.WriteString(line)
			default:
				// Do not silently turn unknown provenance into a head read.
				return "", false
			}
			continue
		}
		if want >= first {
			out.WriteString(line)
		}
		if want == last {
			return out.String(), true
		}
		want++
	}
	return "", false
}
