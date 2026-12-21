package agent

import (
	"sync"

	"github.com/klarkxy/margo/internal/llm"
)

// Only adjacent tools that explicitly allow parallel reads can overlap.
func scheduleCalls(tools []Tool, calls []*llm.ToolUse, run func(int)) {
	for start := 0; start < len(calls); {
		end := start
		for end < len(calls) {
			tool, ok := findTool(tools, calls[end].Name).(interface{ ReadOnly() bool })
			if calls[end].Name == "run_code" || !ok || !tool.ReadOnly() {
				break
			}
			end++
		}
		if end-start <= 1 {
			run(start)
			start++
			continue
		}

		jobs := make(chan int)
		var workers sync.WaitGroup
		for range min(maxParallelToolCalls, end-start) {
			workers.Go(func() {
				for i := range jobs {
					run(i)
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
