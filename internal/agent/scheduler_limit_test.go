package agent

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/readlimit"
)

func TestExecuteCallsMixedLeafLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job := new(perf.Job)
		ctx := readlimit.WithLimit(perf.WithJob(t.Context(), job), 1)
		started := make(chan string, 3)
		finish := make(chan struct{})
		var cfg RunConfig
		cfg.ToolOutputCap = 100
		for _, name := range []string{"read_file", "read_files", "run_code"} {
			cfg.Tools = append(cfg.Tools, parallelReadFake{funcTool{name, func(ctx context.Context, _ json.RawMessage) (string, error) {
				if name != "read_file" {
					release, err := readlimit.Acquire(ctx)
					if err != nil {
						return "", err
					}
					defer release()
				}
				started <- name
				<-finish
				return name, nil
			}}})
		}
		calls := schedulerCalls("read_files", "read_file", "run_code")
		done := make(chan []llm.Part, 1)
		go func() { done <- executeCalls(ctx, cfg, nil, calls) }()
		synctest.Wait()
		if len(started) != 1 {
			t.Errorf("started %d leaves, want one", len(started))
		}
		close(finish)
		for i, p := range <-done {
			if p.ToolResult.IsError || p.ToolResult.Content != calls[i].Name {
				t.Errorf("result %d: %+v", i, p.ToolResult)
			}
		}
		if got := job.Summary().ToolCalls; got != 3 {
			t.Errorf("counted %d tools", got)
		}
	})
}
