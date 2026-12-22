package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/readlimit"
)

type mixedWorker struct {
	parallelReadFake
	executions chan struct{}
}

func (w mixedWorker) ExecutePTC(ctx context.Context, args json.RawMessage, _ ptcworker.Host) (ptc.Result, error) {
	w.executions <- struct{}{}
	text, err := w.Call(ctx, args)
	data, _ := json.Marshal(text)
	return ptc.Result{Emits: []json.RawMessage{data}}, err
}

func TestExecuteCallsMixedLeafLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job := new(perf.Job)
		ctx := readlimit.WithLimit(perf.WithJob(t.Context(), job), 1)
		executions := make(chan struct{}, 3)
		started := make(chan string, 3)
		finish := make(chan struct{})
		var cfg RunConfig
		cfg.ToolOutputCap = 1024
		for _, name := range []string{"read_file", "read_files", "run_code"} {
			tool := parallelReadFake{funcTool{name, func(ctx context.Context, _ json.RawMessage) (string, error) {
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
			}}}
			if name == "run_code" {
				cfg.Tools = append(cfg.Tools, mixedWorker{tool, executions})
			} else {
				cfg.Tools = append(cfg.Tools, tool)
			}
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
			if p.ToolResult.IsError || !strings.Contains(p.ToolResult.Content, calls[i].Name) {
				t.Errorf("result %d: %+v", i, p.ToolResult)
			}
		}
		if len(executions) != 1 {
			t.Errorf("ExecutePTC calls = %d, want 1", len(executions))
		}
		if got := job.Summary().ToolCalls; got != 2 || len(started) != 3 {
			t.Errorf("counted %d native calls and %d total starts", got, len(started))
		}
	})
}
