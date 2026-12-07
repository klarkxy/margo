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

type contextReadWindow struct {
	tool   string
	prefix string
	first  int
	last   int
	total  int
	bytes  int
}

func isDedupReadTool(name string) bool {
	return name == "read_file" || name == "read_base_file"
}

type readCallArgs struct {
	Path    string `json:"path"`
	Outline bool   `json:"outline"`
}

func parseReadCallArgs(args json.RawMessage) (readCallArgs, bool) {
	var a readCallArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return readCallArgs{}, false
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
// output header. Outline outputs ("[outline]") and deduplication receipts are
// ignored so they never shadow full body reads.
func parseReadHeader(content string) (prefix string, first, last, total int, ok bool) {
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
// successful non-outline read_file / read_base_file results without modifying
// any prior message.
func collectContextReads(messages []llm.Message) []contextReadWindow {
	type pendingCall struct {
		name    string
		path    string
		outline bool
		valid   bool
	}
	callsByID := map[string]pendingCall{}
	var reads []contextReadWindow
	for _, msg := range messages {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && isDedupReadTool(p.ToolUse.Name) {
					args, ok := parseReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = pendingCall{
						name:    p.ToolUse.Name,
						path:    args.Path,
						outline: args.Outline,
						valid:   ok,
					}
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				c, ok := callsByID[p.ToolResult.ToolUseID]
				if !ok || !c.valid || c.outline || len(p.ToolResult.Content) < readDedupMinBytes {
					continue
				}
				prefix, first, last, total, parsed := parseReadHeader(p.ToolResult.Content)
				if !parsed || !headerMatchesCall(c.name, c.path, prefix) {
					continue
				}
				reads = append(reads, contextReadWindow{
					tool:   c.name,
					prefix: prefix,
					first:  first,
					last:   last,
					total:  total,
					bytes:  len(p.ToolResult.Content),
				})
			}
		}
	}
	return reads
}

func dedupReadResult(call *llm.ToolUse, content string, prior []contextReadWindow) string {
	if call == nil || !isDedupReadTool(call.Name) || len(content) < readDedupMinBytes || len(prior) == 0 {
		return content
	}
	args, ok := parseReadCallArgs(call.Args)
	if !ok || args.Outline {
		return content
	}
	prefix, first, last, total, ok := parseReadHeader(content)
	if !ok || !headerMatchesCall(call.Name, args.Path, prefix) {
		return content
	}
	for _, w := range prior {
		if w.tool == call.Name && w.prefix == prefix && w.total == total && w.first <= first && last <= w.last {
			return fmt.Sprintf("[Unchanged in context: %s lines %d-%d (of %d lines) are identical to the earlier read of lines %d-%d above.]\n", prefix, first, last, total, w.first, w.last)
		}
	}
	return content
}
