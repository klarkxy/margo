package review

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/source"
)

type rebuttalEvidence struct {
	Path string  `json:"path"`
	Line float64 `json:"line"`
}

func hasRebuttalReply(replies []source.ThreadReply) bool {
	for _, reply := range replies {
		if strings.TrimSpace(reply.Body) != "" {
			return true
		}
	}
	return false
}

type recheckRead struct {
	path, output string
	first, last  int
}

type recheckFileReader struct {
	agent.Tool
	mu    sync.Mutex
	reads []recheckRead
}

func trackRecheckReads(toolset []agent.Tool) ([]agent.Tool, *recheckFileReader) {
	reader := &recheckFileReader{}
	for i, tool := range toolset {
		if tool.Name() == "read_file" {
			reader.Tool = tool
			toolset = slices.Clone(toolset)
			toolset[i] = reader
			break
		}
	}
	return toolset, reader
}

func (r *recheckFileReader) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	output, err := r.Tool.Call(ctx, raw)
	if err != nil {
		return output, err
	}
	if path, first, last, ok := agent.HeadReadWindow(raw, output); ok {
		r.mu.Lock()
		r.reads = append(r.reads, recheckRead{path: path, output: output, first: first, last: last})
		r.mu.Unlock()
	}
	return output, nil
}

func (e rebuttalEvidence) readPath(reads []recheckRead) string {
	if e.Path == "" || strings.ContainsAny(e.Path, "\r\n") || e.Line < 1 || float64(int(e.Line)) != e.Line {
		return ""
	}
	normalized := path.Clean(strings.ReplaceAll(e.Path, "\\", "/"))
	line := int(e.Line)
	for _, read := range reads {
		if read.path == normalized && read.first <= line && line <= read.last && read.containsLine(line) {
			return read.path
		}
	}
	return ""
}

func (r recheckRead) containsLine(number int) bool {
	numbered := fmt.Sprintf("%5d  ", number)
	for line := range strings.Lines(r.output) {
		if strings.HasPrefix(line, "[dependency fallback:") {
			return false
		} else if strings.HasPrefix(line, numbered) {
			return true
		}
	}
	return false
}
