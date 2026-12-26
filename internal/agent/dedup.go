package agent

import (
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

const readDedupMinBytes = 400

const baseVersionPrefix = "base version of "

const hardTruncatedSuffix = "\n[output truncated]\n"

type contextReadWindow struct {
	tool    string
	prefix  string
	first   int
	last    int
	total   int
	content string
}

// Each run owns its index. Parse inherited or resumed history only when a
// successful source read needs it, then add subsequent results in call order.
type contextReads struct {
	initialized bool
	windows     []contextReadWindow
}

func (r *contextReads) dedup(messages []llm.Message, call *llm.ToolUse, content string) string {
	if call == nil || (!isSingleDedupReadTool(call.Name) && call.Name != "read_files") {
		return content
	}
	if !r.initialized {
		r.windows = collectContextReads(messages)
		r.initialized = true
	}
	content, r.windows = dedupAndRecordCallResult(call, content, r.windows)
	return content
}

func isSingleDedupReadTool(name string) bool {
	return name == "read_file" || name == "read_base_file"
}

func effectiveReadToolName(base bool) string {
	if base {
		return "read_base_file"
	}
	return "read_file"
}

type readCallArgs struct {
	Path    string `json:"path"`
	Outline bool   `json:"outline"`
}

type batchReadItemArgs struct {
	Path    string `json:"path"`
	Outline bool   `json:"outline"`
	Base    bool   `json:"base"`
}

type batchReadCallArgs struct {
	Files []batchReadItemArgs `json:"files"`
}

func parseReadCallArgs(args json.RawMessage) (readCallArgs, bool) {
	var a readCallArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return readCallArgs{}, false
	}
	return a, true
}

func parseBatchReadCallArgs(args json.RawMessage) (batchReadCallArgs, bool) {
	var a batchReadCallArgs
	if err := json.Unmarshal(args, &a); err != nil || len(a.Files) == 0 {
		return batchReadCallArgs{}, false
	}
	for _, item := range a.Files {
		if _, ok := cleanDedupPath(item.Path); !ok {
			return batchReadCallArgs{}, false
		}
	}
	return a, true
}

func cleanDedupPath(raw string) (string, bool) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", false
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." {
		return "", false
	}
	return cleaned, true
}

func headerMatchesCall(toolName, rawPath, prefix string) bool {
	cleaned, ok := cleanDedupPath(rawPath)
	if !ok {
		return false
	}
	actual := prefix
	if toolName == "read_base_file" {
		if !strings.HasPrefix(prefix, baseVersionPrefix) {
			return false
		}
		actual = strings.TrimPrefix(prefix, baseVersionPrefix)
	} else if strings.HasPrefix(prefix, baseVersionPrefix) {
		return false
	}
	isAbs := strings.HasPrefix(cleaned, "/") || (len(cleaned) >= 2 && cleaned[1] == ':')
	if !isAbs {
		return actual == cleaned
	}
	return actual == cleaned || strings.HasSuffix(cleaned, "/"+actual)
}

func parseReadHeader(content string) (prefix string, first, last, total int, ok bool) {
	if strings.HasSuffix(content, hardTruncatedSuffix) {
		return "", 0, 0, 0, false
	}
	rest := content
	for len(rest) > 0 {
		line := rest
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = ""
		}
		if strings.HasPrefix(line, "[adjusted:") {
			continue
		}
		if strings.HasPrefix(line, "[Unchanged in context:") {
			return "", 0, 0, 0, false
		}
		marker := " (lines "
		idx := strings.LastIndex(line, marker)
		if idx <= 0 || !strings.HasSuffix(line, ")") {
			return "", 0, 0, 0, false
		}
		prefix = line[:idx]
		if strings.HasSuffix(prefix, " [outline]") {
			return "", 0, 0, 0, false
		}
		span := line[idx+len(marker) : len(line)-1]
		rangePart, totalPart, hasOf := strings.Cut(span, " of ")
		if !hasOf {
			return "", 0, 0, 0, false
		}
		firstStr, lastStr, hasDash := strings.Cut(rangePart, "-")
		if !hasDash {
			return "", 0, 0, 0, false
		}
		f, err1 := strconv.Atoi(firstStr)
		l, err2 := strconv.Atoi(lastStr)
		tot, err3 := strconv.Atoi(totalPart)
		if err1 != nil || err2 != nil || err3 != nil || f < 1 || l < f || tot < l {
			return "", 0, 0, 0, false
		}
		return prefix, f, l, tot, true
	}
	return "", 0, 0, 0, false
}

func splitBatchReadSections(content string, count int) ([]string, bool) {
	if count <= 0 || strings.HasSuffix(content, compactedSuffix) {
		return nil, false
	}
	firstHeader := fmt.Sprintf("=== [1/%d] ===\n", count)
	if !strings.HasPrefix(content, firstHeader) {
		return nil, false
	}
	sections := make([]string, count)
	pos := len(firstHeader)
	for i := 2; i <= count; i++ {
		marker := fmt.Sprintf("\n=== [%d/%d] ===\n", i, count)
		idx := strings.Index(content[pos:], marker)
		if idx < 0 {
			return nil, false
		}
		sections[i-2] = content[pos : pos+idx+1]
		pos += idx + len(marker)
	}
	sections[count-1] = content[pos:]
	if count > 1 && strings.Contains(sections[count-1], fmt.Sprintf("\n=== [%d/%d] ===\n", count, count)) {
		return nil, false
	}
	return sections, true
}

func extractReadWindow(toolName, rawPath string, outline bool, body string) (contextReadWindow, bool) {
	// A folded range references a role-specific diff. A later recheck
	// must be able to request the actual numbered evidence independently.
	if outline || len(body) < readDedupMinBytes || strings.Contains(body, "\n[Same as diff:") {
		return contextReadWindow{}, false
	}
	prefix, first, last, total, ok := parseReadHeader(body)
	if !ok || !headerMatchesCall(toolName, rawPath, prefix) {
		return contextReadWindow{}, false
	}
	return contextReadWindow{
		tool:    toolName,
		prefix:  prefix,
		first:   first,
		last:    last,
		total:   total,
		content: body,
	}, true
}

func HeadReadWindow(raw json.RawMessage, output string) (path string, first, last int, ok bool) {
	args, valid := parseReadCallArgs(raw)
	if !valid || args.Outline {
		return "", 0, 0, false
	}
	path, first, last, _, ok = parseReadHeader(output)
	return path, first, last, ok && headerMatchesCall("read_file", args.Path, path)
}

type ReadSection struct {
	Offset int
	Path   string
	Output string
	First  int
	Last   int
	Base   bool
}

// BatchHeadReadWindows is the evidence boundary for inline findings.
// Base-side lines are never eligible to substantiate a current-head claim.
func BatchHeadReadWindows(raw json.RawMessage, output string) []ReadSection {
	return batchReadWindows(raw, output, false)
}

// BatchReadWindows includes both sides for the shared survey handoff.
func BatchReadWindows(raw json.RawMessage, output string) []ReadSection {
	return batchReadWindows(raw, output, true)
}

func batchReadWindows(raw json.RawMessage, output string, includeBase bool) []ReadSection {
	args, ok := parseBatchReadCallArgs(raw)
	if !ok {
		return nil
	}
	sections, ok := splitBatchReadSections(output, len(args.Files))
	if !ok {
		return nil
	}
	var out []ReadSection
	pos := 0
	for i, sec := range sections {
		start := pos + len(fmt.Sprintf("=== [%d/%d] ===\n", i+1, len(sections)))
		pos = start + len(sec)
		item := args.Files[i]
		if item.Base && !includeBase || item.Outline {
			continue
		}
		path, first, last, _, ok := parseReadHeader(sec)
		if ok && headerMatchesCall(effectiveReadToolName(item.Base), item.Path, path) {
			out = append(out, ReadSection{Offset: start, Path: strings.TrimPrefix(path, baseVersionPrefix), Output: sec, First: first, Last: last, Base: item.Base})
		}
	}
	return out
}

func collectContextReads(messages []llm.Message) []contextReadWindow {
	type pendingCall struct {
		name    string
		path    string
		outline bool
		batch   []batchReadItemArgs
		valid   bool
	}
	callsByID := map[string]pendingCall{}
	var reads []contextReadWindow
	for _, msg := range messages {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse == nil {
					continue
				}
				switch {
				case isSingleDedupReadTool(p.ToolUse.Name):
					args, ok := parseReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = pendingCall{
						name:    p.ToolUse.Name,
						path:    args.Path,
						outline: args.Outline,
						valid:   ok,
					}
				case p.ToolUse.Name == "read_files":
					args, ok := parseBatchReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = pendingCall{
						name:  "read_files",
						batch: args.Files,
						valid: ok,
					}
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				c, ok := callsByID[p.ToolResult.ToolUseID]
				if !ok || !c.valid {
					continue
				}
				if c.name == "read_files" {
					sections, ok := splitBatchReadSections(p.ToolResult.Content, len(c.batch))
					if !ok {
						continue
					}
					for i, sec := range sections {
						item := c.batch[i]
						if w, ok := extractReadWindow(effectiveReadToolName(item.Base), item.Path, item.Outline, sec); ok {
							reads = append(reads, w)
						}
					}
					continue
				}
				if w, ok := extractReadWindow(c.name, c.path, c.outline, p.ToolResult.Content); ok {
					reads = append(reads, w)
				}
			}
		}
	}
	return reads
}

// Matching paths, ranges and line counts do not prove that the displayed
// text is identical. A live file or an installed dependency may have changed.
func identicalReadLines(prev, next contextReadWindow) bool {
	if prev.content == next.content {
		return true
	}
	// Exclude headers and pagination footers when comparing a subrange.
	start := fmt.Sprintf("\n%5d  ", next.first)
	_, a, foundA := strings.Cut(prev.content, start)
	_, b, foundB := strings.Cut(next.content, start)
	if !foundA || !foundB {
		return false
	}
	for n := next.last - next.first; n >= 0; n-- {
		left, restA, completeA := strings.Cut(a, "\n")
		right, restB, completeB := strings.Cut(b, "\n")
		if !completeA || !completeB || left != right {
			return false
		}
		a, b = restA, restB
	}
	return true
}

func (w contextReadWindow) receipt(first, last int) string {
	return fmt.Sprintf("[Unchanged in context: %s lines %d-%d (of %d lines) are identical to the earlier read of lines %d-%d above.]\n", w.prefix, first, last, w.total, w.first, w.last)
}

// ResolveHeadReadReceipts recovers only the numbered ranges that a resumed
// worker actually requested. Its inherited history alone is not evidence.
// A fresh disk read could produce a different answer from the saved one.
func ResolveHeadReadReceipts(prior []llm.Message, call *llm.ToolUse, output string) []ReadSection {
	if call == nil || !strings.Contains(output, dedupReceiptPrefix) || strings.HasSuffix(output, hardTruncatedSuffix) {
		return nil
	}
	var reads []contextReadWindow
	var restored []ReadSection
	resolve := func(path, body string) {
		first, last, ok := parseDedupReceiptSpan(body)
		if !ok {
			return
		}
		if reads == nil {
			reads = collectContextReads(prior)
		}
		for i := len(reads) - 1; i >= 0; i-- {
			w := reads[i]
			if w.tool != "read_file" || w.first > last || w.last < first || !strings.HasPrefix(body, dedupReceiptPrefix+" "+w.prefix+" lines ") || !headerMatchesCall(w.tool, path, w.prefix) {
				continue
			}
			if w.first <= first && last <= w.last && body == w.receipt(first, last) {
				restored = append(restored, ReadSection{Path: w.prefix, First: first, Last: last, Output: w.content})
			}
			break
		}
	}
	switch call.Name {
	case "read_file":
		if args, ok := parseReadCallArgs(call.Args); ok && !args.Outline {
			resolve(args.Path, output)
		}
	case "read_files":
		args, ok := parseBatchReadCallArgs(call.Args)
		if !ok {
			return nil
		}
		sections, ok := splitBatchReadSections(output, len(args.Files))
		if !ok {
			return nil
		}
		for i, item := range args.Files {
			if !item.Base && !item.Outline {
				resolve(item.Path, sections[i])
			}
		}
	}
	return restored
}

func dedupSingleSection(toolName, rawPath string, outline bool, body string, prior []contextReadWindow) (string, []contextReadWindow) {
	w, ok := extractReadWindow(toolName, rawPath, outline, body)
	if !ok {
		return body, prior
	}
	for i := len(prior) - 1; i >= 0; i-- {
		prev := prior[i]
		if prev.tool != toolName || prev.prefix != w.prefix || prev.last < w.first || prev.first > w.last {
			continue
		}
		if prev.total == w.total && prev.first <= w.first && w.last <= prev.last && identicalReadLines(prev, w) {
			return prev.receipt(w.first, w.last), prior
		}
		// Do not skip over a more recent conflicting range.
		break
	}
	return body, append(prior, w)
}

func dedupAndRecordCallResult(call *llm.ToolUse, content string, prior []contextReadWindow) (string, []contextReadWindow) {
	if call == nil {
		return content, prior
	}
	if isSingleDedupReadTool(call.Name) {
		args, ok := parseReadCallArgs(call.Args)
		if !ok {
			return content, prior
		}
		return dedupSingleSection(call.Name, args.Path, args.Outline, content, prior)
	}
	if call.Name == "read_files" {
		args, ok := parseBatchReadCallArgs(call.Args)
		if !ok {
			return content, prior
		}
		sections, ok := splitBatchReadSections(content, len(args.Files))
		if !ok {
			return content, prior
		}
		n := len(sections)
		var out strings.Builder
		changed := false
		for i, sec := range sections {
			item := args.Files[i]
			var nextSec string
			nextSec, prior = dedupSingleSection(effectiveReadToolName(item.Base), item.Path, item.Outline, sec, prior)
			if nextSec != sec {
				changed = true
			}
			fmt.Fprintf(&out, "=== [%d/%d] ===\n%s", i+1, n, nextSec)
		}
		if !changed {
			return content, prior
		}
		return out.String(), prior
	}
	return content, prior
}
