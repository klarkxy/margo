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
	tool   string
	prefix string
	first  int
	last   int
	total  int
	bytes  int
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

// cleanDedupPath validates and normalizes a tool path argument for dedup
// matching. Paths containing newlines or CR are rejected so a crafted filename
// cannot forge a renderRead header line for another file.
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
	// If the call passed a relative path, require exact match with the header.
	// Absolute paths may have been stripped to repo-relative by tools.cleanPath,
	// so verify the cleaned path ends with the repo-relative header path.
	isAbs := strings.HasPrefix(cleaned, "/") || (len(cleaned) >= 2 && cleaned[1] == ':')
	if !isAbs {
		return actual == cleaned
	}
	return actual == cleaned || strings.HasSuffix(cleaned, "/"+actual)
}

// parseReadHeader extracts (prefix, first, last, total) from a renderRead
// output header. Outline outputs ("[outline]"), deduplication receipts, and
// hard-truncated payloads ("[output truncated]") are ignored so they never
// shadow unread lines.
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

// splitBatchReadSections extracts the N bodies framed by "=== [i/N] ===\n"
// headers in a read_files tool result.
func splitBatchReadSections(content string, count int) ([]string, bool) {
	if count <= 0 || strings.HasSuffix(content, hardTruncatedSuffix) {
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
	if outline || len(body) < readDedupMinBytes {
		return contextReadWindow{}, false
	}
	prefix, first, last, total, ok := parseReadHeader(body)
	if !ok || !headerMatchesCall(toolName, rawPath, prefix) {
		return contextReadWindow{}, false
	}
	return contextReadWindow{
		tool:   toolName,
		prefix: prefix,
		first:  first,
		last:   last,
		total:  total,
		bytes:  len(body),
	}, true
}

// HeadReadWindow returns the repository-relative window from a full read_file result.
func HeadReadWindow(raw json.RawMessage, output string) (path string, first, last int, ok bool) {
	args, valid := parseReadCallArgs(raw)
	if !valid || args.Outline {
		return "", 0, 0, false
	}
	path, first, last, _, ok = parseReadHeader(output)
	return path, first, last, ok && headerMatchesCall("read_file", args.Path, path)
}

// collectContextReads scans existing messages (including inherited history) for
// successful non-outline read_file, read_base_file, and read_files results
// without modifying any prior message.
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

func dedupSingleSection(toolName, rawPath string, outline bool, body string, prior []contextReadWindow) (string, []contextReadWindow) {
	w, ok := extractReadWindow(toolName, rawPath, outline, body)
	if !ok {
		return body, prior
	}
	for _, prev := range prior {
		if prev.tool == toolName && prev.prefix == w.prefix && prev.total == w.total && prev.first <= w.first && w.last <= prev.last {
			receipt := fmt.Sprintf("[Unchanged in context: %s lines %d-%d (of %d lines) are identical to the earlier read of lines %d-%d above.]\n", w.prefix, w.first, w.last, w.total, prev.first, prev.last)
			return receipt, prior
		}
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
