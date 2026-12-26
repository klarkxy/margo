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
	calls := make(map[string]*llm.ToolUse)
	for i, msg := range next.Messages[next.BaseHistoryLen:] {
		for j, part := range msg.Parts {
			if call := part.ToolUse; call != nil {
				calls[call.ID] = call
			}
			result := part.ToolResult
			if result == nil || result.IsError || !strings.Contains(result.Content, dedupReceiptPrefix) {
				continue
			}
			call := calls[result.ToolUseID]
			if call == nil {
				return false
			}
			if !isSingleDedupReadTool(call.Name) && call.Name != "read_files" {
				continue
			}
			before := old.Messages[:old.BaseHistoryLen+i]
			after := next.Messages[:next.BaseHistoryLen+i]
			content, ok := rebaseReadResult(call, result.Content, before, after)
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

func rebaseReadResult(call *llm.ToolUse, content string, before, after []llm.Message) (string, bool) {
	var oldReads, newReads []contextReadWindow
	restore := func(tool, path, section string) (string, bool) {
		if !IsDedupReceipt(section) {
			return section, true
		}
		first, last, ok := parseDedupReceiptSpan(section)
		if !ok {
			return "", false
		}
		if oldReads == nil {
			oldReads = collectContextReads(before)
			newReads = collectContextReads(after)
		}
		old, ok := receiptSource(oldReads, tool, path, section, first, last)
		if !ok {
			return "", false
		}
		if current, ok := receiptSource(newReads, tool, path, section, first, last); ok && current.content == old.content {
			return section, true
		}
		return old.numberedExcerpt(first, last)
	}
	if call.Name != "read_files" {
		args, ok := parseReadCallArgs(call.Args)
		if !ok || args.Outline {
			return "", false
		}
		return restore(call.Name, args.Path, content)
	}
	args, ok := parseBatchReadCallArgs(call.Args)
	if !ok {
		return "", false
	}
	parts, ok := splitBatchReadSections(content, len(args.Files))
	if !ok {
		return "", false
	}
	var out strings.Builder
	for i, part := range parts {
		item := args.Files[i]
		if item.Outline && IsDedupReceipt(part) {
			return "", false
		}
		body, ok := restore(effectiveReadToolName(item.Base), item.Path, part)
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
