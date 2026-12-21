package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/llm"
)

type parallelReadFake struct{ funcTool }

func (parallelReadFake) ReadOnly() bool { return true }

func schedulerCalls(names ...string) []*llm.ToolUse {
	calls := make([]*llm.ToolUse, len(names))
	for i, name := range names {
		calls[i] = &llm.ToolUse{ID: strconv.Itoa(i), Name: name, Args: json.RawMessage(`{}`)}
	}
	return calls
}

func TestExecuteCallsWriterWaitsForReadsAndBlocksLaterCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release, approve := make(chan struct{}), make(chan struct{})
		var reads, writes atomic.Int32
		cfg := RunConfig{ToolOutputCap: 100, Tools: []Tool{
			parallelReadFake{funcTool{"read", func(context.Context, json.RawMessage) (string, error) {
				reads.Add(1)
				<-release
				return "read", nil
			}}},
			funcTool{"write", func(context.Context, json.RawMessage) (string, error) {
				writes.Add(1)
				<-approve
				return "write", nil
			}},
		}}
		calls := schedulerCalls("read", "read", "write", "write", "read", "read", "read", "read", "read")
		done := make(chan []llm.Part, 1)
		go func() { done <- executeCalls(t.Context(), cfg, nil, calls) }()
		synctest.Wait()
		if reads.Load() != 2 || writes.Load() != 0 {
			t.Errorf("before release: reads=%d writes=%d", reads.Load(), writes.Load())
		}
		close(release)
		synctest.Wait()
		if reads.Load() != 2 || writes.Load() != 1 {
			t.Errorf("pending approval: reads=%d writes=%d", reads.Load(), writes.Load())
		}
		close(approve)
		results := <-done
		for i, call := range calls {
			if r := results[i].ToolResult; r.IsError || r.ToolUseID != call.ID || r.Content != call.Name {
				t.Fatalf("call %d: %+v", i, r)
			}
		}
	})
}

func TestExecuteCallsCancellationSkipsQueuedReadsAndWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var started atomic.Int32
		block := func(ctx context.Context, _ json.RawMessage) (string, error) {
			started.Add(1)
			<-ctx.Done()
			return "", ctx.Err()
		}
		cfg := RunConfig{Tools: []Tool{parallelReadFake{funcTool{"read", block}}, funcTool{"write", block}}}
		calls := schedulerCalls("read", "read", "read", "read", "read", "write", "read")
		done := make(chan []llm.Part, 1)
		go func() { done <- executeCalls(ctx, cfg, nil, calls) }()
		synctest.Wait()
		cancel()
		results := <-done
		if got := started.Load(); got != 4 {
			t.Fatalf("started %d calls, want 4", got)
		}
		for i, call := range calls {
			if r := results[i].ToolResult; !r.IsError || r.ToolUseID != call.ID || r.Content != context.Canceled.Error() {
				t.Fatalf("call %d: %+v", i, r)
			}
		}
	})
}

func TestExecuteCallsErrorsStayInOrder(t *testing.T) {
	cfg := RunConfig{ToolOutputCap: 100, Tools: []Tool{
		parallelReadFake{funcTool{"fail", func(context.Context, json.RawMessage) (string, error) {
			return "", errors.New("offline")
		}}},
		parallelReadFake{funcTool{"panic", func(context.Context, json.RawMessage) (string, error) {
			panic("broken")
		}}},
		stubTool{"ok", "done"},
	}}
	calls := schedulerCalls("fail", "panic", "missing", "ok", "ok")
	calls[3].Args = json.RawMessage(`[]`)
	results := executeCalls(t.Context(), cfg, nil, calls)
	for i, call := range calls {
		if r := results[i].ToolResult; r.ToolUseID != call.ID || r.IsError != (i < 4) {
			t.Fatalf("call %d: %+v", i, r)
		}
	}
	if results[0].ToolResult.Content != "offline" || results[4].ToolResult.Content != "done" {
		t.Fatal("lost tool error or subsequent success")
	}
}
