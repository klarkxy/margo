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
	var args struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(raw, &args) == nil {
		r.mu.Lock()
		r.reads = append(r.reads, recheckRead{path: path.Clean(strings.ReplaceAll(args.Path, "\\", "/")), output: output})
		r.mu.Unlock()
	}
	return output, nil
}

func (e rebuttalEvidence) wasRead(reads []recheckRead) bool {
	if e.Path == "" || strings.ContainsAny(e.Path, "\r\n") || e.Line < 1 || float64(int(e.Line)) != e.Line {
		return false
	}
	for _, read := range reads {
		if read.path == e.Path && e.inReadOutput(read.output) {
			return true
		}
	}
	return false
}

func (e rebuttalEvidence) inReadOutput(content string) bool {
	header := e.Path + " (lines "
	numbered := fmt.Sprintf("%5d  ", int(e.Line))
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
