package review

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type rebuttalEvidence struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

func hasRebuttalReply(replies []source.ThreadReply) bool {
	for _, reply := range replies {
		if strings.TrimSpace(reply.Body) != "" {
			return true
		}
	}
	return false
}

func (e rebuttalEvidence) wasRead(messages []llm.Message) bool {
	if e.Path == "" || strings.ContainsAny(e.Path, "\r\n") || e.Line < 1 {
		return false
	}
	reads := map[string]bool{}
	for _, message := range messages {
		for _, part := range message.Parts {
			if call := part.ToolUse; part.Kind == llm.PartToolUse && call != nil {
				var args struct {
					Path string `json:"path"`
				}
				reads[call.ID] = call.Name == "read_file" && json.Unmarshal(call.Args, &args) == nil && args.Path == e.Path
			}
			if result := part.ToolResult; part.Kind == llm.PartToolResult && result != nil &&
				reads[result.ToolUseID] && !result.IsError && e.inReadOutput(result.Content) {
				return true
			}
		}
	}
	return false
}

func (e rebuttalEvidence) inReadOutput(content string) bool {
	header := e.Path + " (lines "
	numbered := fmt.Sprintf("%5d  ", e.Line)
	for line := range strings.Lines(content) {
		if header != "" {
			if strings.HasPrefix(line, "[adjusted:") {
				continue
			}
			if !strings.HasPrefix(line, header) || !strings.HasSuffix(line, ")\n") {
				return false
			}
			header = ""
		} else if strings.HasPrefix(line, "[dependency fallback:") {
			return false
		} else if strings.HasPrefix(line, numbered) {
			return true
		}
	}
	return false
}
