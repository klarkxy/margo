package agent

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

const readDedupMinBytes = 400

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

func isOutlineCall(args json.RawMessage) bool {
	var a struct {
		Outline bool `json:"outline"`
	}
	return json.Unmarshal(args, &a) == nil && a.Outline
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

// collectContextReads scans existing messages (including inherited history) for
// successful non-outline read_file / read_base_file results without modifying
// any prior message.
func collectContextReads(messages []llm.Message) []contextReadWindow {
	type pendingCall struct {
		name    string
		outline bool
	}
	callsByID := map[string]pendingCall{}
	var reads []contextReadWindow
	for _, msg := range messages {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && isDedupReadTool(p.ToolUse.Name) {
					callsByID[p.ToolUse.ID] = pendingCall{
						name:    p.ToolUse.Name,
						outline: isOutlineCall(p.ToolUse.Args),
					}
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				c, ok := callsByID[p.ToolResult.ToolUseID]
				if !ok || c.outline || len(p.ToolResult.Content) < readDedupMinBytes {
					continue
				}
				prefix, first, last, total, parsed := parseReadHeader(p.ToolResult.Content)
				if !parsed {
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
	if call == nil || !isDedupReadTool(call.Name) || isOutlineCall(call.Args) || len(content) < readDedupMinBytes || len(prior) == 0 {
		return content
	}
	prefix, first, last, total, ok := parseReadHeader(content)
	if !ok {
		return content
	}
	for _, w := range prior {
		if w.tool == call.Name && w.prefix == prefix && w.first <= first && last <= w.last {
			return fmt.Sprintf("[Unchanged in context: %s lines %d-%d (of %d lines) are identical to the earlier read of lines %d-%d above.]\n", prefix, first, last, total, w.first, w.last)
		}
	}
	return content
}
