package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// A receipt must refer to a consistent overlapping window with the exact same
// path, side, original range and total line count used by deduplication, with
// no newer overlapping window of the same fold state showing conflicting text.
func receiptSource(reads []contextReadWindow, tool, path, body string, first, last int) (contextReadWindow, bool) {
	var newer []contextReadWindow
	for i := len(reads) - 1; i >= 0; i-- {
		w := reads[i]
		if w.tool != tool || w.first > last || w.last < first || !strings.HasPrefix(body, dedupReceiptPrefix+" "+w.prefix+" lines ") || !headerMatchesCall(tool, path, w.prefix) {
			continue
		}
		if w.first <= first && last <= w.last && body == w.receipt(first, last) {
			for _, nw := range newer {
				if nw.folded != w.folded {
					continue
				}
				ovFirst := max(nw.first, first)
				ovLast := min(nw.last, last)
				if ovFirst <= ovLast && (nw.total != w.total || !identicalOverlapLines(nw, w, ovFirst, ovLast)) {
					return contextReadWindow{}, false
				}
			}
			return w, true
		}
		newer = append(newer, w)
	}
	return contextReadWindow{}, false
}

func exactReceiptSource(outputs []exactToolOutput, tool, argsKey string, size int) (exactToolOutput, bool) {
	for i := len(outputs) - 1; i >= 0; i-- {
		o := outputs[i]
		if o.tool != tool || o.argsKey != argsKey {
			continue
		}
		return o, len(o.content) == size
	}
	return exactToolOutput{}, false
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
	beforeReads, beforeExact := collectContextHistory(old.Messages[:old.BaseHistoryLen], old.BaseHistoryLen)
	afterReads, afterExact := collectContextHistory(next.Messages[:next.BaseHistoryLen], next.BaseHistoryLen)
	reads := receiptHistory{
		before:      beforeReads,
		after:       afterReads,
		beforeExact: beforeExact,
		afterExact:  afterExact,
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
			if !isSingleDedupReadTool(call.Name) && call.Name != "read_files" && !isExactDedupToolName(call.Name) {
				if strings.Contains(result.Content, dedupReceiptPrefix) {
					return false
				}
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
	before, after           []contextReadWindow
	beforeExact, afterExact []exactToolOutput
}

func (r *receiptHistory) restoreExact(tool, argsKey, section string) (string, bool) {
	if !IsDedupReceipt(section) {
		if len(section) >= readDedupMinBytes {
			entry := exactToolOutput{tool: tool, argsKey: argsKey, content: section}
			r.beforeExact = append(r.beforeExact, entry)
			r.afterExact = append(r.afterExact, entry)
		}
		return section, true
	}
	wantTool, size, ok := parseExactDedupReceipt(section)
	if !ok || wantTool != tool {
		return "", false
	}
	old, ok := exactReceiptSource(r.beforeExact, tool, argsKey, size)
	if !ok {
		return "", false
	}
	if current, ok := exactReceiptSource(r.afterExact, tool, argsKey, size); ok && current.content == old.content {
		return section, true
	}
	r.afterExact = append(r.afterExact, old)
	return old.content, true
}

func (r *receiptHistory) restoreInline(tool, path, section string) (string, bool) {
	prefix, _, _, total, ok := parseReadHeader(section)
	if !ok || !headerMatchesCall(tool, path, prefix) {
		return "", false
	}
	var out strings.Builder
	var expanded strings.Builder
	changed := false
	for line := range strings.Lines(section) {
		first, last, isMarker := parseInlineDedupLine(line, prefix)
		if !isMarker {
			expanded.WriteString(line)
			out.WriteString(line)
			continue
		}
		oldLines, ok := extractRangeLinesFromWindows(r.before, tool, prefix, total, first, last)
		if !ok {
			return "", false
		}
		expanded.WriteString(oldLines)
		if curLines, ok := extractRangeLinesFromWindows(r.after, tool, prefix, total, first, last); ok && curLines == oldLines {
			out.WriteString(line)
			continue
		}
		out.WriteString(oldLines)
		changed = true
	}
	final := section
	if changed {
		final = out.String()
	}
	r.before = append(r.before, extractReadWindows(tool, path, false, section, true)...)
	r.after = append(r.after, extractReadWindows(tool, path, false, final, true)...)
	// Both histories can reconstruct this folded read. Preserve its identity
	// for a following whole-range receipt without indexing hidden lines.
	if strings.Contains(section, "\n[Same as diff:") {
		for _, w := range extractReadWindows(tool, path, false, expanded.String(), true) {
			if w.folded {
				r.before = append(r.before, w)
				if final == section || strings.Contains(final, "\n"+dedupReceiptPrefix) {
					r.after = append(r.after, w)
				}
			}
		}
	}
	return final, true
}

func extractRangeLinesFromWindows(reads []contextReadWindow, tool, prefix string, total, first, last int) (string, bool) {
	var out strings.Builder
	for no := first; no <= last; no++ {
		found := false
		for i := len(reads) - 1; i >= 0; i-- {
			w := reads[i]
			if w.folded || w.tool != tool || w.prefix != prefix || w.first > no || no > w.last {
				continue
			}
			if w.total != total {
				return "", false
			}
			line, ok := extractSingleNumberedLine(w.content, no)
			if !ok {
				return "", false
			}
			out.WriteString(line)
			found = true
			break
		}
		if !found {
			return "", false
		}
	}
	return out.String(), true
}

func extractSingleNumberedLine(content string, lineNo int) (string, bool) {
	marker := fmt.Sprintf("\n%5d  ", lineNo)
	_, rest, ok := strings.Cut(content, marker)
	if !ok {
		return "", false
	}
	body, _, complete := strings.Cut(rest, "\n")
	if !complete {
		return "", false
	}
	return fmt.Sprintf("%5d  %s\n", lineNo, body), true
}

func (r *receiptHistory) restore(tool, path string, outline bool, argsKey, section string) (string, bool) {
	if outline {
		return r.restoreExact(tool, argsKey, section)
	}
	if !IsDedupReceipt(section) {
		if strings.Contains(section, "\n"+dedupReceiptPrefix) {
			return r.restoreInline(tool, path, section)
		}
		ws := extractReadWindows(tool, path, false, section, true)
		r.before = append(r.before, ws...)
		r.after = append(r.after, ws...)
		return section, true
	}
	first, last, ok := parseDedupReceiptSpan(section)
	if !ok {
		return "", false
	}
	old, ok := receiptSource(r.before, tool, path, section, first, last)
	if !ok {
		return "", false
	}
	if current, ok := receiptSource(r.after, tool, path, section, first, last); ok && current.content == old.content {
		return section, true
	}
	if old.folded {
		return "", false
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
	if isExactDedupToolName(call.Name) {
		return r.restoreExact(call.Name, canonicalToolArgs(call.Args), content)
	}
	if call.Name != "read_files" {
		args, ok := parseReadCallArgs(call.Args)
		if !ok {
			return unparsed()
		}
		return r.restore(call.Name, args.Path, args.Outline, canonicalToolArgs(call.Args), content)
	}
	args, ok := parseBatchReadCallArgs(call.Args)
	if !ok {
		return unparsed()
	}
	parts, ok := splitBatchReadSections(content, len(args.Files))
	if !ok {
		if strings.Contains(content, dedupReceiptPrefix) {
			return "", false
		}
		for i, sec := range splitCompactedBatchSections(content, len(args.Files)) {
			if sec == "" {
				continue
			}
			item := args.Files[i]
			toolName := effectiveReadToolName(item.Base)
			if item.Outline {
				if len(sec) >= readDedupMinBytes && !IsDedupReceipt(sec) {
					entry := exactToolOutput{tool: toolName, argsKey: canonicalBatchOutlineArgs(item), content: sec}
					r.beforeExact = append(r.beforeExact, entry)
					r.afterExact = append(r.afterExact, entry)
				}
				continue
			}
			ws := extractReadWindows(toolName, item.Path, false, sec, true)
			r.before = append(r.before, ws...)
			r.after = append(r.after, ws...)
		}
		return content, true
	}
	var out strings.Builder
	for i, part := range parts {
		item := args.Files[i]
		toolName := effectiveReadToolName(item.Base)
		argsKey := ""
		if item.Outline {
			argsKey = canonicalBatchOutlineArgs(item)
		}
		body, ok := r.restore(toolName, item.Path, item.Outline, argsKey, part)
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
