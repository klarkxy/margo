package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

const (
	readDedupMinBytes    = 400
	partialDedupMinLines = 15
)

const baseVersionPrefix = "base version of "

const hardTruncatedSuffix = "\n[output truncated]\n"

type contextReadWindow struct {
	tool    string
	prefix  string
	first   int
	last    int
	total   int
	content string
	folded  bool
}

type exactToolOutput struct {
	tool    string
	argsKey string
	content string
}

type readsSnapshot struct {
	initialized bool
	windows     int
	exact       int
}

// Each run owns its index. Parse inherited or resumed history only when a
// successful tool result needs it, then add subsequent results in call order.
type contextReads struct {
	initialized bool
	windows     []contextReadWindow
	exact       []exactToolOutput
}

func (r *contextReads) snapshot() readsSnapshot {
	if r == nil {
		return readsSnapshot{}
	}
	return readsSnapshot{
		initialized: r.initialized,
		windows:     len(r.windows),
		exact:       len(r.exact),
	}
}

func (r *contextReads) restore(s readsSnapshot) {
	if r == nil {
		return
	}
	if !s.initialized {
		r.initialized = false
		r.windows = nil
		r.exact = nil
		return
	}
	r.initialized = true
	if s.windows <= len(r.windows) {
		r.windows = r.windows[:s.windows]
	}
	if s.exact <= len(r.exact) {
		r.exact = r.exact[:s.exact]
	}
}

func (r *contextReads) dedup(messages []llm.Message, frozenEnd int, call *llm.ToolUse, content string) string {
	if call == nil {
		return content
	}
	if !isSingleDedupReadTool(call.Name) && call.Name != "read_files" && !isExactDedupToolName(call.Name) {
		return content
	}
	if !r.initialized {
		r.windows, r.exact = collectContextHistory(messages, frozenEnd)
		r.initialized = true
	}
	content, r.windows, r.exact = dedupAndRecordCallFull(call, content, r.windows, r.exact, true)
	return content
}

func isSingleDedupReadTool(name string) bool {
	return name == "read_file" || name == "read_base_file"
}

func isExactDedupToolName(name string) bool {
	switch name {
	case "grep", "find_files", "read_diff", "git_log", "blame", "file_stats", "read_discussion":
		return true
	default:
		return false
	}
}

func isExactDedupCall(call *llm.ToolUse) bool {
	if call == nil {
		return false
	}
	if isExactDedupToolName(call.Name) {
		return true
	}
	if isSingleDedupReadTool(call.Name) {
		args, ok := parseReadCallArgs(call.Args)
		return ok && args.Outline
	}
	return false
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
	Path      string `json:"path"`
	StartLine *int   `json:"start_line,omitempty"`
	EndLine   *int   `json:"end_line,omitempty"`
	Outline   bool   `json:"outline"`
	Base      bool   `json:"base"`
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

func canonicalToolArgs(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(trimmed)
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return string(trimmed)
	}
	return string(encoded)
}

func canonicalBatchOutlineArgs(item batchReadItemArgs) string {
	cleaned, ok := cleanDedupPath(item.Path)
	if !ok {
		cleaned = item.Path
	}
	m := map[string]any{
		"path":    cleaned,
		"outline": true,
	}
	if item.StartLine != nil {
		m["start_line"] = *item.StartLine
	}
	if item.EndLine != nil {
		m["end_line"] = *item.EndLine
	}
	if item.Base {
		m["base"] = true
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func exactDedupReceipt(toolName string, size int) string {
	return fmt.Sprintf("[Unchanged in context: identical %s result (%d bytes) already shown above.]\n", toolName, size)
}

func parseExactDedupReceipt(content string) (toolName string, size int, ok bool) {
	trimmed := strings.TrimSpace(content)
	const prefix = "[Unchanged in context: identical "
	const suffix = " bytes) already shown above.]"
	if !strings.HasPrefix(trimmed, prefix) || !strings.HasSuffix(trimmed, suffix) {
		return "", 0, false
	}
	inner := trimmed[len(prefix) : len(trimmed)-len(suffix)]
	name, sizeStr, found := strings.Cut(inner, " result (")
	if !found || name == "" {
		return "", 0, false
	}
	n, err := strconv.Atoi(sizeStr)
	if err != nil || n < 0 {
		return "", 0, false
	}
	return name, n, true
}

func formatInlineDedupLine(prefix string, first, last, total int) string {
	return fmt.Sprintf("[Unchanged in context: %s lines %d-%d (of %d) already shown above]\n", prefix, first, last, total)
}

func parseInlineDedupLine(line, wantPrefix string) (first, last int, ok bool) {
	if !strings.HasSuffix(line, " already shown above]\n") {
		return 0, 0, false
	}
	head := dedupReceiptPrefix + " " + wantPrefix + " lines "
	if !strings.HasPrefix(line, head) {
		return 0, 0, false
	}
	rest := line[len(head) : len(line)-len(" already shown above]\n")]
	rangePart, totalPart, hasOf := strings.Cut(rest, " (of ")
	if !hasOf || !strings.HasSuffix(totalPart, ")") {
		return 0, 0, false
	}
	totalPart = totalPart[:len(totalPart)-1]
	firstStr, lastStr, hasDash := strings.Cut(rangePart, "-")
	if !hasDash {
		return 0, 0, false
	}
	f, err1 := strconv.Atoi(firstStr)
	l, err2 := strconv.Atoi(lastStr)
	tot, err3 := strconv.Atoi(totalPart)
	if err1 != nil || err2 != nil || err3 != nil || f < 1 || l < f || tot < l {
		return 0, 0, false
	}
	return f, l, true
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

// splitCompactedBatchSections salvages complete, uncorrupted leading sections
// from a compacted read_files output so prior non-truncated sections can still
// seed deduplication. Any section spanning the ellipsis gap is skipped.
func splitCompactedBatchSections(content string, count int) []string {
	if count <= 1 || !strings.HasSuffix(content, compactedSuffix) {
		return nil
	}
	firstHeader := fmt.Sprintf("=== [1/%d] ===\n", count)
	if !strings.HasPrefix(content, firstHeader) {
		return nil
	}
	sections := make([]string, count)
	pos := len(firstHeader)
	for i := 2; i <= count; i++ {
		marker := fmt.Sprintf("\n=== [%d/%d] ===\n", i, count)
		idx := strings.Index(content[pos:], marker)
		if idx < 0 {
			break
		}
		sec := content[pos : pos+idx+1]
		if strings.Contains(sec, "…") || strings.HasSuffix(sec, hardTruncatedSuffix) || strings.HasSuffix(sec, compactedSuffix) {
			break
		}
		sections[i-2] = sec
		pos += idx + len(marker)
	}
	return sections
}

func extractReadWindow(toolName, rawPath string, outline bool, body string) (contextReadWindow, bool) {
	// A folded range references a role-specific diff. A later recheck
	// must be able to request the actual numbered evidence independently.
	if outline || len(body) < readDedupMinBytes || strings.Contains(body, "\n[Same as diff:") || strings.Contains(body, "\n"+dedupReceiptPrefix) {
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

// extractReadWindows extracts all deduplicable windows from a read result.
// Plain reads produce a single window; reads containing diff-folding markers
// or inline dedup markers emit each contiguous verbatim numbered segment as a
// standalone window, and when allowFolded is true (same-run turns after
// frozenEnd) also record the full folded read for exact same-agent dedup.
func extractReadWindows(toolName, rawPath string, outline bool, body string, allowFolded bool) []contextReadWindow {
	if outline || len(body) < readDedupMinBytes {
		return nil
	}
	hasFolded := strings.Contains(body, "\n[Same as diff:")
	hasInlineDedup := strings.Contains(body, "\n"+dedupReceiptPrefix)
	if !hasFolded && !hasInlineDedup {
		if w, ok := extractReadWindow(toolName, rawPath, false, body); ok {
			return []contextReadWindow{w}
		}
		return nil
	}
	prefix, first, last, total, ok := parseReadHeader(body)
	if !ok || !headerMatchesCall(toolName, rawPath, prefix) {
		return nil
	}
	var out []contextReadWindow
	var notes strings.Builder
	var seg strings.Builder
	segFirst := 0
	segLast := 0
	want := first
	pastHeader := false
	seenBody := false
	flush := func() {
		if segFirst == 0 || segLast < segFirst {
			seg.Reset()
			segFirst, segLast = 0, 0
			return
		}
		var full strings.Builder
		fmt.Fprintf(&full, "%s (lines %d-%d of %d)\n", prefix, segFirst, segLast, total)
		full.WriteString(notes.String())
		full.WriteString(seg.String())
		s := full.String()
		if len(s) >= readDedupMinBytes {
			out = append(out, contextReadWindow{
				tool:    toolName,
				prefix:  prefix,
				first:   segFirst,
				last:    segLast,
				total:   total,
				content: s,
			})
		}
		seg.Reset()
		segFirst, segLast = 0, 0
	}
	headerLine := fmt.Sprintf("%s (lines %d-%d of %d)\n", prefix, first, last, total)
	for line := range strings.Lines(body) {
		if !pastHeader {
			if line == headerLine {
				pastHeader = true
			}
			continue
		}
		if !seenBody && IsDependencySourceNote(line) && strings.HasSuffix(line, "]\n") {
			notes.WriteString(line)
			continue
		}
		if strings.HasPrefix(line, "[Same as diff: head lines ") {
			var f, l int
			if _, err := fmt.Sscanf(line, "[Same as diff: head lines %d-%d]", &f, &l); err == nil && f == want && l >= f && l <= last && line == fmt.Sprintf("[Same as diff: head lines %d-%d]\n", f, l) {
				seenBody = true
				flush()
				want = l + 1
				continue
			}
			break
		}
		if f, l, ok := parseInlineDedupLine(line, prefix); ok && f == want && l >= f && l <= last {
			seenBody = true
			flush()
			want = l + 1
			continue
		}
		if want <= last && strings.HasPrefix(line, fmt.Sprintf("%5d  ", want)) && strings.HasSuffix(line, "\n") {
			seenBody = true
			if segFirst == 0 {
				segFirst = want
			}
			seg.WriteString(line)
			segLast = want
			want++
			continue
		}
		break
	}
	flush()
	if allowFolded && hasFolded && !hasInlineDedup {
		out = append(out, contextReadWindow{
			tool:    toolName,
			prefix:  prefix,
			first:   first,
			last:    last,
			total:   total,
			content: body,
			folded:  true,
		})
	}
	return out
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
	reads, _ := collectContextHistory(messages, len(messages))
	return reads
}

func collectContextHistory(messages []llm.Message, frozenEnd int) ([]contextReadWindow, []exactToolOutput) {
	type pendingCall struct {
		name    string
		path    string
		outline bool
		argsKey string
		batch   []batchReadItemArgs
		valid   bool
		exact   bool
	}
	callsByID := map[string]pendingCall{}
	var reads []contextReadWindow
	var exact []exactToolOutput
	for msgIdx, msg := range messages {
		allowFolded := msgIdx >= frozenEnd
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
						argsKey: canonicalToolArgs(p.ToolUse.Args),
						valid:   ok,
						exact:   ok && args.Outline,
					}
				case p.ToolUse.Name == "read_files":
					args, ok := parseBatchReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = pendingCall{
						name:  "read_files",
						batch: args.Files,
						valid: ok,
					}
				case isExactDedupToolName(p.ToolUse.Name):
					callsByID[p.ToolUse.ID] = pendingCall{
						name:    p.ToolUse.Name,
						argsKey: canonicalToolArgs(p.ToolUse.Args),
						valid:   true,
						exact:   true,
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
				content := p.ToolResult.Content
				if c.exact {
					if len(content) >= readDedupMinBytes && !IsDedupReceipt(content) {
						exact = append(exact, exactToolOutput{tool: c.name, argsKey: c.argsKey, content: content})
					}
					continue
				}
				if c.name == "read_files" {
					sections, ok := splitBatchReadSections(content, len(c.batch))
					if !ok {
						sections = splitCompactedBatchSections(content, len(c.batch))
					}
					for i, sec := range sections {
						if sec == "" {
							continue
						}
						item := c.batch[i]
						toolName := effectiveReadToolName(item.Base)
						if item.Outline {
							if len(sec) >= readDedupMinBytes && !IsDedupReceipt(sec) {
								exact = append(exact, exactToolOutput{
									tool:    toolName,
									argsKey: canonicalBatchOutlineArgs(item),
									content: sec,
								})
							}
							continue
						}
						reads = append(reads, extractReadWindows(toolName, item.Path, false, sec, allowFolded)...)
					}
					continue
				}
				reads = append(reads, extractReadWindows(c.name, c.path, c.outline, content, allowFolded)...)
			}
		}
	}
	return reads, exact
}

// Matching paths, ranges and line counts do not prove that the displayed
// text is identical. A live file or an installed dependency may have changed.
func identicalReadLines(prev, next contextReadWindow) bool {
	if prev.content == next.content {
		return true
	}
	return identicalOverlapLines(prev, next, next.first, next.last)
}

func identicalOverlapLines(prev, next contextReadWindow, first, last int) bool {
	if first > last {
		return true
	}
	if prev.first == next.first && prev.last == next.last && prev.content == next.content {
		return true
	}
	start := fmt.Sprintf("\n%5d  ", first)
	_, a, foundA := strings.Cut(prev.content, start)
	_, b, foundB := strings.Cut(next.content, start)
	if !foundA || !foundB {
		return false
	}
	for n := last - first; n >= 0; n-- {
		left, restA, completeA := strings.Cut(a, "\n")
		right, restB, completeB := strings.Cut(b, "\n")
		if !completeA || !completeB || left != right {
			return false
		}
		a, b = restA, restB
	}
	return true
}

func parseNumberedWindowLines(w contextReadWindow) (preamble string, lines []string, footer string, ok bool) {
	if w.first < 1 || w.last < w.first {
		return "", nil, "", false
	}
	var preBuf, footBuf strings.Builder
	lines = make([]string, 0, w.last-w.first+1)
	want := w.first
	started := false
	done := false
	for line := range strings.Lines(w.content) {
		if done {
			footBuf.WriteString(line)
			continue
		}
		if !started {
			if strings.HasPrefix(line, fmt.Sprintf("%5d  ", want)) && strings.HasSuffix(line, "\n") {
				started = true
				lines = append(lines, line)
				want++
				if want > w.last {
					done = true
				}
				continue
			}
			preBuf.WriteString(line)
			continue
		}
		if strings.HasPrefix(line, fmt.Sprintf("%5d  ", want)) && strings.HasSuffix(line, "\n") {
			lines = append(lines, line)
			want++
			if want > w.last {
				done = true
			}
			continue
		}
		return "", nil, "", false
	}
	if !done || len(lines) != w.last-w.first+1 {
		return "", nil, "", false
	}
	return preBuf.String(), lines, footBuf.String(), true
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
	ensureReads := func() {
		if reads == nil {
			reads = collectContextReads(prior)
		}
	}
	resolve := func(path, body string) {
		if IsDedupReceipt(body) {
			first, last, ok := parseDedupReceiptSpan(body)
			if !ok {
				return
			}
			ensureReads()
			if w, ok := receiptSource(reads, "read_file", path, body, first, last); ok {
				restored = append(restored, ReadSection{Path: w.prefix, First: first, Last: last, Output: w.content})
			}
			return
		}
		prefix, _, _, total, ok := parseReadHeader(body)
		if !ok || !headerMatchesCall("read_file", path, prefix) {
			return
		}
		ensureReads()
		for line := range strings.Lines(body) {
			first, last, ok := parseInlineDedupLine(line, prefix)
			if !ok {
				continue
			}
			var runWin *contextReadWindow
			runFirst, runLast := 0, 0
			flushRun := func() {
				if runWin != nil && runFirst > 0 && runLast >= runFirst {
					restored = append(restored, ReadSection{Path: runWin.prefix, First: runFirst, Last: runLast, Output: runWin.content})
				}
				runWin, runFirst, runLast = nil, 0, 0
			}
			for no := first; no <= last; no++ {
				var matched *contextReadWindow
				for i := len(reads) - 1; i >= 0; i-- {
					w := &reads[i]
					if w.folded || w.tool != "read_file" || w.prefix != prefix || w.first > no || no > w.last {
						continue
					}
					if w.total == total {
						matched = w
					}
					break
				}
				if matched == nil {
					flushRun()
					continue
				}
				if runWin == matched && runLast+1 == no {
					runLast = no
				} else {
					flushRun()
					runWin, runFirst, runLast = matched, no, no
				}
			}
			flushRun()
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

func collapseOverlappingReadLines(toolName, rawPath string, w contextReadWindow, prior []contextReadWindow) (string, bool, []contextReadWindow) {
	preamble, lines, footer, ok := parseNumberedWindowLines(w)
	if !ok || len(lines) < partialDedupMinLines {
		return w.content, false, nil
	}
	type parsedPrior struct {
		w      contextReadWindow
		parsed bool
		ok     bool
		lines  []string
	}
	var cands []parsedPrior
	for i := len(prior) - 1; i >= 0; i-- {
		prev := prior[i]
		if prev.folded || prev.tool != toolName || prev.prefix != w.prefix || prev.last < w.first || prev.first > w.last {
			continue
		}
		cands = append(cands, parsedPrior{w: prev})
	}
	if len(cands) == 0 {
		return w.content, false, nil
	}
	covered := make([]bool, len(lines))
	for idx, line := range lines {
		no := w.first + idx
		for ci := range cands {
			c := &cands[ci]
			if c.w.first > no || no > c.w.last {
				continue
			}
			if c.w.total == w.total {
				if !c.parsed {
					c.parsed = true
					_, c.lines, _, c.ok = parseNumberedWindowLines(c.w)
				}
				if c.ok && c.lines[no-c.w.first] == line {
					covered[idx] = true
				}
			}
			// Always stop at the newest prior window covering this line so edits
			// are never shadowed by older reads.
			break
		}
	}
	collapse := make([]bool, len(lines))
	anyCollapsed := false
	for i := 0; i < len(lines); {
		if !covered[i] {
			i++
			continue
		}
		j := i
		runBytes := 0
		for j < len(lines) && covered[j] {
			runBytes += len(lines[j])
			j++
		}
		if j-i >= partialDedupMinLines && runBytes >= readDedupMinBytes {
			for k := i; k < j; k++ {
				collapse[k] = true
			}
			anyCollapsed = true
		}
		i = j
	}
	if !anyCollapsed {
		return w.content, false, nil
	}
	var out strings.Builder
	out.WriteString(preamble)
	for i := 0; i < len(lines); {
		if collapse[i] {
			j := i
			for j < len(lines) && collapse[j] {
				j++
			}
			out.WriteString(formatInlineDedupLine(w.prefix, w.first+i, w.first+j-1, w.total))
			i = j
			continue
		}
		out.WriteString(lines[i])
		i++
	}
	out.WriteString(footer)
	rendered := out.String()
	return rendered, true, extractReadWindows(toolName, rawPath, false, rendered, false)
}

func dedupSingleSection(toolName, rawPath string, outline bool, body string, prior []contextReadWindow) (string, []contextReadWindow) {
	return dedupSingleSectionWithFold(toolName, rawPath, outline, body, prior, false)
}

func dedupSingleSectionWithFold(toolName, rawPath string, outline bool, body string, prior []contextReadWindow, allowFolded bool) (string, []contextReadWindow) {
	if outline || len(body) < readDedupMinBytes {
		return body, prior
	}
	if strings.Contains(body, "\n[Same as diff:") {
		prefix, first, last, total, ok := parseReadHeader(body)
		if !ok || !headerMatchesCall(toolName, rawPath, prefix) {
			return body, prior
		}
		if allowFolded {
			for i := len(prior) - 1; i >= 0; i-- {
				prev := prior[i]
				if prev.tool != toolName || prev.prefix != prefix || prev.last < first || prev.first > last {
					continue
				}
				if prev.folded && prev.total == total && prev.first == first && prev.last == last && prev.content == body {
					return prev.receipt(first, last), prior
				}
				if prev.folded {
					break
				}
			}
		}
		windows := extractReadWindows(toolName, rawPath, false, body, allowFolded)
		if collapsed, ok := collapseFoldedSegments(toolName, rawPath, body, windows, prior); ok {
			next := append(prior, extractReadWindows(toolName, rawPath, false, collapsed, false)...)
			// Retain the original only for exact same-run comparison. It must
			// never supply numbered lines for a different read.
			if allowFolded && len(windows) > 0 && windows[len(windows)-1].folded {
				next = append(next, windows[len(windows)-1])
			}
			return collapsed, next
		}
		return body, append(prior, windows...)
	}
	w, ok := extractReadWindow(toolName, rawPath, false, body)
	if !ok {
		return body, prior
	}
	for i := len(prior) - 1; i >= 0; i-- {
		prev := prior[i]
		if prev.folded || prev.tool != toolName || prev.prefix != w.prefix || prev.last < w.first || prev.first > w.last {
			continue
		}
		ovFirst := max(prev.first, w.first)
		ovLast := min(prev.last, w.last)
		if prev.total != w.total || !identicalOverlapLines(prev, w, ovFirst, ovLast) {
			// Do not skip over a more recent conflicting range.
			break
		}
		if prev.first <= w.first && w.last <= prev.last {
			return prev.receipt(w.first, w.last), prior
		}
	}
	if collapsed, changed, segments := collapseOverlappingReadLines(toolName, rawPath, w, prior); changed {
		return collapsed, append(prior, segments...)
	}
	return body, append(prior, w)
}

func dedupExactOutput(toolName, argsKey, content string, prior []exactToolOutput) (string, []exactToolOutput) {
	if len(content) < readDedupMinBytes || IsDedupReceipt(content) {
		return content, prior
	}
	for i := len(prior) - 1; i >= 0; i-- {
		prev := prior[i]
		if prev.tool != toolName || prev.argsKey != argsKey {
			continue
		}
		if prev.content == content {
			return exactDedupReceipt(toolName, len(content)), prior
		}
		// Do not skip over a newer conflicting result for the same call.
		break
	}
	return content, append(prior, exactToolOutput{tool: toolName, argsKey: argsKey, content: content})
}

func dedupAndRecordCallResult(call *llm.ToolUse, content string, prior []contextReadWindow) (string, []contextReadWindow) {
	out, nextPrior, _ := dedupAndRecordCallFull(call, content, prior, nil, false)
	return out, nextPrior
}

func dedupAndRecordCallFull(call *llm.ToolUse, content string, prior []contextReadWindow, priorExact []exactToolOutput, allowFolded bool) (string, []contextReadWindow, []exactToolOutput) {
	if call == nil {
		return content, prior, priorExact
	}
	if isSingleDedupReadTool(call.Name) {
		args, ok := parseReadCallArgs(call.Args)
		if !ok {
			return content, prior, priorExact
		}
		if args.Outline {
			out, nextExact := dedupExactOutput(call.Name, canonicalToolArgs(call.Args), content, priorExact)
			return out, prior, nextExact
		}
		out, nextPrior := dedupSingleSectionWithFold(call.Name, args.Path, false, content, prior, allowFolded)
		return out, nextPrior, priorExact
	}
	if isExactDedupToolName(call.Name) {
		out, nextExact := dedupExactOutput(call.Name, canonicalToolArgs(call.Args), content, priorExact)
		return out, prior, nextExact
	}
	if call.Name == "read_files" {
		args, ok := parseBatchReadCallArgs(call.Args)
		if !ok {
			return content, prior, priorExact
		}
		sections, ok := splitBatchReadSections(content, len(args.Files))
		if !ok {
			for i, sec := range splitCompactedBatchSections(content, len(args.Files)) {
				if sec == "" {
					continue
				}
				item := args.Files[i]
				toolName := effectiveReadToolName(item.Base)
				if item.Outline {
					if len(sec) >= readDedupMinBytes && !IsDedupReceipt(sec) {
						priorExact = append(priorExact, exactToolOutput{
							tool:    toolName,
							argsKey: canonicalBatchOutlineArgs(item),
							content: sec,
						})
					}
					continue
				}
				prior = append(prior, extractReadWindows(toolName, item.Path, false, sec, allowFolded)...)
			}
			return content, prior, priorExact
		}
		n := len(sections)
		var out strings.Builder
		changed := false
		for i, sec := range sections {
			item := args.Files[i]
			toolName := effectiveReadToolName(item.Base)
			var nextSec string
			if item.Outline {
				nextSec, priorExact = dedupExactOutput(toolName, canonicalBatchOutlineArgs(item), sec, priorExact)
			} else {
				nextSec, prior = dedupSingleSectionWithFold(toolName, item.Path, false, sec, prior, allowFolded)
			}
			if nextSec != sec {
				changed = true
			}
			fmt.Fprintf(&out, "=== [%d/%d] ===\n%s", i+1, n, nextSec)
		}
		if !changed {
			return content, prior, priorExact
		}
		return out.String(), prior, priorExact
	}
	return content, prior, priorExact
}
