package agent

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/klarkxy/margo/internal/llm"
)

// A group is local to adjacent read-only calls of one tool. Start the
// optional preload inside the first validated call, under its read permit.
// Each call still has independent validation, ordering, output and errors.
type readGroup struct {
	once sync.Once
	args []json.RawMessage
}

func (g *readGroup) preload(ctx context.Context, tool Tool) {
	if g == nil || len(g.args) < 2 {
		return
	}
	if p, ok := tool.(interface {
		PreloadReads(context.Context, []json.RawMessage)
	}); ok {
		g.once.Do(func() { p.PreloadReads(ctx, g.args) })
	}
}

// Only adjacent tools that explicitly allow parallel reads can overlap.
func scheduleCalls(tools []Tool, calls []*llm.ToolUse, run func(int, *readGroup)) {
	for start := 0; start < len(calls); {
		end := start
		for end < len(calls) {
			tool, ok := findTool(tools, calls[end].Name).(interface{ ReadOnly() bool })
			if !ok || !tool.ReadOnly() {
				break
			}
			end++
		}
		if end-start <= 1 {
			run(start, nil)
			start++
			continue
		}

		groups := make(map[string]*readGroup)
		for _, call := range calls[start:end] {
			if call.Name != "read_file" && call.Name != "read_base_file" {
				continue
			}
			if groups[call.Name] == nil {
				groups[call.Name] = new(readGroup)
			}
			groups[call.Name].args = append(groups[call.Name].args, call.Args)
		}
		jobs := make(chan int)
		var workers sync.WaitGroup
		for range min(maxParallelToolCalls, end-start) {
			workers.Go(func() {
				for i := range jobs {
					run(i, groups[calls[i].Name])
				}
			})
		}
		for i := start; i < end; i++ {
			jobs <- i
		}
		close(jobs)
		workers.Wait()
		start = end
	}
}
