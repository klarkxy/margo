package review

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

type rebuttalEvidence struct {
	Path string  `json:"path"`
	Line float64 `json:"line"`
}

const maxRebuttalEvidenceLine = 1_000_000_000

func recheckReason(language, en, zh, ja string) string {
	switch language {
	case "zh":
		return zh
	case "ja":
		return ja
	default:
		return en
	}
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
	paged        bool
}

type recheckFileReader struct {
	agent.Tool
	outputs   *agent.OutputStore
	batchTool agent.Tool
	mu        sync.Mutex
	reads     []recheckRead
	head      string
	pages     map[string][]byteSpan
}

type recheckBatchFileReader struct {
	agent.Tool
	tracker *recheckFileReader
}

func trackRecheckReads(toolset []agent.Tool) ([]agent.Tool, *recheckFileReader) {
	reader := &recheckFileReader{}
	cloned := false
	for i, tool := range toolset {
		switch tool.Name() {
		case "read_result":
			reader.outputs, _ = tool.(*agent.OutputStore)
		case "read_file":
			if !cloned {
				toolset = slices.Clone(toolset)
				cloned = true
			}
			reader.Tool = tool
			toolset[i] = reader
		case "read_files":
			if !cloned {
				toolset = slices.Clone(toolset)
				cloned = true
			}
			reader.batchTool = tool
			toolset[i] = &recheckBatchFileReader{Tool: tool, tracker: reader}
		}
	}
	return toolset, reader
}

func (r *recheckFileReader) seedFromResumedTurnCheckpoint(ctx context.Context, cp *agent.TurnCheckpoint) {
	if r == nil || cp == nil || cp.BaseHistoryLen < 0 || cp.BaseHistoryLen >= len(cp.Messages) {
		return
	}
	cp.ReplayInlineReads(r.head, r.recordPage)
	for _, page := range cp.CompactedPages {
		r.recordPage(page)
	}
	if len(cp.CompactedReads) > 0 {
		r.mu.Lock()
		for _, cr := range cp.CompactedReads {
			if cr.Path != "" && cr.First >= 1 && cr.Last >= cr.First {
				r.reads = append(r.reads, recheckRead{path: cr.Path, first: cr.First, last: cr.Last, paged: true})
			}
		}
		r.mu.Unlock()
	}
	callsByID := map[string]*llm.ToolUse{}
	for _, msg := range cp.Messages[cp.BaseHistoryLen:] {
		for _, part := range msg.Parts {
			switch part.Kind {
			case llm.PartToolUse:
				if part.ToolUse != nil && (part.ToolUse.Name == "read_file" || part.ToolUse.Name == "read_files" || part.ToolUse.Name == "read_result" || part.ToolUse.Name == "run_code") {
					callsByID[part.ToolUse.ID] = part.ToolUse
				}
			case llm.PartToolResult:
				if part.ToolResult == nil || part.ToolResult.IsError {
					continue
				}
				tu, ok := callsByID[part.ToolResult.ToolUseID]
				if !ok {
					continue
				}
				content := part.ToolResult.Content
				switch tu.Name {
				case "read_result":
					if r.outputs != nil {
						if page, ok := r.outputs.DeliveredPage(tu.Args, content); ok {
							r.recordPage(page)
						}
					}
				case "read_file":
					if p, first, last, ok := agent.HeadReadWindow(tu.Args, content); ok {
						r.mu.Lock()
						r.reads = append(r.reads, recheckRead{path: p, output: content, first: first, last: last})
						r.mu.Unlock()
					} else if strings.HasPrefix(content, "[Unchanged in context:") && r.Tool != nil {
						_, _ = r.Call(ctx, tu.Args)
					}
				case "read_files":
					if windows := agent.BatchHeadReadWindows(tu.Args, content); len(windows) > 0 {
						r.mu.Lock()
						for _, w := range windows {
							r.reads = append(r.reads, recheckRead{path: w.Path, output: w.Output, first: w.First, last: w.Last})
						}
						r.mu.Unlock()
					} else if !strings.HasSuffix(content, "\n[output truncated]\n") && strings.Contains(content, "[Unchanged in context:") && r.batchTool != nil {
						if out, err := r.batchTool.Call(ctx, tu.Args); err == nil {
							if windows := agent.BatchHeadReadWindows(tu.Args, out); len(windows) > 0 {
								r.mu.Lock()
								for _, w := range windows {
									r.reads = append(r.reads, recheckRead{path: w.Path, output: w.Output, first: w.First, last: w.Last})
								}
								r.mu.Unlock()
							}
						}
					}
				}
			}
		}
	}
}

func (r *recheckFileReader) ReadJSON(ctx context.Context, raw json.RawMessage, cap int) (json.RawMessage, error) {
	return agent.StructuredRead(ctx, r.Tool, raw, cap)
}

func (r *recheckBatchFileReader) ReadJSON(ctx context.Context, raw json.RawMessage, cap int) (json.RawMessage, error) {
	return agent.StructuredRead(ctx, r.Tool, raw, cap)
}

func (r *recheckFileReader) ReadOnly() bool {
	t, ok := r.Tool.(interface{ ReadOnly() bool })
	return ok && t.ReadOnly()
}

func (r *recheckFileReader) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	output, err := r.Tool.Call(ctx, raw)
	if err != nil || len(output) > agent.ModelOutputCap || strings.ContainsRune(output, 0) {
		return output, err
	}
	if path, first, last, ok := agent.HeadReadWindow(raw, output); ok {
		r.mu.Lock()
		r.reads = append(r.reads, recheckRead{path: path, output: output, first: first, last: last})
		r.mu.Unlock()
	}
	return output, nil
}

func (r *recheckBatchFileReader) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	output, err := r.Tool.Call(ctx, raw)
	if err != nil || len(output) > agent.ModelOutputCap || strings.ContainsRune(output, 0) {
		return output, err
	}
	if windows := agent.BatchHeadReadWindows(raw, output); len(windows) > 0 {
		r.tracker.mu.Lock()
		for _, w := range windows {
			r.tracker.reads = append(r.tracker.reads, recheckRead{path: w.Path, output: w.Output, first: w.First, last: w.Last})
		}
		r.tracker.mu.Unlock()
	}
	return output, nil
}

func (e rebuttalEvidence) normalizedPath() string {
	if strings.TrimSpace(e.Path) == "" || strings.ContainsAny(e.Path, "\r\n\x00") {
		return ""
	}
	normalized := path.Clean(strings.ReplaceAll(e.Path, "\\", "/"))
	if normalized == "." || normalized == ".." || strings.HasPrefix(normalized, "../") ||
		path.IsAbs(normalized) || (len(normalized) > 1 && normalized[1] == ':') {
		return ""
	}
	return normalized
}

func (e rebuttalEvidence) validLine() bool {
	return e.Line >= 1 && e.Line <= maxRebuttalEvidenceLine && math.Trunc(e.Line) == e.Line
}

func (e rebuttalEvidence) readPath(reads []recheckRead) string {
	normalized := e.normalizedPath()
	if normalized == "" || !e.validLine() {
		return ""
	}
	line := int(e.Line)
	for _, read := range reads {
		if read.path == normalized && read.first <= line && line <= read.last && read.containsLine(line) {
			return read.path
		}
	}
	return ""
}

func (r recheckRead) containsLine(number int) bool {
	if r.paged {
		return true
	}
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

type byteSpan struct{ start, end int }

func (r *recheckFileReader) recordPage(page agent.ReadPage) {
	if page.Head != r.head {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pages == nil {
		r.pages = make(map[string][]byteSpan)
	}
	spans := r.pages[page.ID]
	merged := byteSpan{page.Start, page.End}
	keep := spans[:0]
	for _, s := range spans {
		if s.start <= page.Start && s.end >= page.End {
			return
		}
		if s.end < page.Start || s.start > page.End {
			keep = append(keep, s)
			continue
		}
		merged.start = min(merged.start, s.start)
		merged.end = max(merged.end, s.end)
	}
	r.pages[page.ID] = append(keep, merged)
	for _, w := range page.Windows {
		lo, _ := slices.BinarySearch(w.Bounds, merged.start)
		hi, exact := slices.BinarySearch(w.Bounds, merged.end)
		if !exact {
			hi--
		}
		if lo < hi {
			r.reads = append(r.reads, recheckRead{path: w.Path, first: w.First + lo, last: w.First + hi - 1, paged: true})
		}
	}
}
