package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestStreamMetricsIncludeFailedSurveyWithoutCompletedTurns(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		const idle = 2 * time.Minute
		metrics := NewMetricsCollector(RunMetricsInit{Mode: "survey"})
		obs := metrics.AgentObserver(AgentMeta{Name: "survey", Kind: "survey"})
		cfg := agent.RunConfig{Model: "fake", Effort: "high", IdleTimeout: idle, Observer: obs}
		calls := 0
		stream := &streamDropRouteStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			calls++
			time.Sleep(req.IdleTimeout)
			if calls == 1 {
				return nil, &llm.StreamIdleError{Idle: idle, BeforeHeaders: true}
			}
			return []llm.Event{
				{Kind: llm.EventUsage, Usage: &llm.Usage{}},
				{Kind: llm.EventTextDelta, Phase: "omitted"},
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{}},
			}, &llm.StreamIdleError{Idle: idle}
		}}
		start := time.Now()
		res, err := agent.Run(t.Context(), stream, cfg, []llm.Part{{Text: "omitted"}})
		wait := (time.Since(start) - 2*idle).Milliseconds()
		var breaker *llm.StreamBreakerError
		if calls != 2 || !errors.As(err, &breaker) || llm.IsTransientError(err) || !llm.IsFailoverEligibleError(err) ||
			len(res.Messages) != 1 || wait < 1000 || wait > 2500 {
			t.Fatalf("calls=%d messages=%d wait=%d err=%v", calls, len(res.Messages), wait, err)
		}
		if err := metrics.WriteTo(&Artifacts{Dir: dir}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "metrics.json"))
		if err != nil {
			t.Fatal(err)
		}
		var got RunMetrics
		if err := json.Unmarshal(data, &got); err != nil || len(got.Agents) != 1 || bytes.Contains(data, []byte("omitted")) {
			t.Fatalf("invalid metrics or leaked content: %v", err)
		}
		a := got.Agents[0]
		want := agent.StreamMetrics{
			IdleBeforeHeaders: agent.StreamIdleMetrics{Count: 1, RetryWaitMs: wait},
			IdleBeforeOutput:  agent.StreamIdleMetrics{Count: 1},
			Retries:           1, RetryWaitMs: wait,
		}
		if a.Stream != want || a.Turns != 0 || a.ZeroUsageTurns != 0 || a.Turn1CacheHitRate != 0 {
			t.Fatalf("failed survey: %+v, want stream %+v", a, want)
		}
	})
}

func TestStreamMetricsBilledPartialOutputAndInterruptedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metrics := NewMetricsCollector(RunMetricsInit{})
		obs := metrics.AgentObserver(AgentMeta{Name: "reviewer"})
		cfg := agent.RunConfig{Model: "fake", Observer: obs}
		usage := llm.Usage{CacheRead: 400, Output: 6}
		calls := 0
		stream := &streamDropRouteStreamer{handler: func(llm.Request) ([]llm.Event, error) {
			calls++
			switch calls {
			case 1:
				return []llm.Event{
					{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{SignatureDelta: "partial"}},
					{Kind: llm.EventUsage, Usage: &usage},
				}, &llm.StreamIdleError{}
			case 2:
				return []llm.Event{{Kind: llm.EventTextDelta, Text: "done"}, {Kind: llm.EventDone, StopReason: "stop"}}, nil
			default:
				return []llm.Event{{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: "partial"}}}, &llm.StreamIdleError{}
			}
		}}
		start := time.Now()
		res, err := agent.Run(t.Context(), stream, cfg, []llm.Part{{Text: "task"}})
		wait := time.Since(start).Milliseconds()
		if err != nil || calls != 2 || res.Usage != usage || res.Text != "done" || wait < 2000 || wait > 2500 {
			t.Fatalf("calls=%d wait=%d usage=%+v err=%v", calls, wait, res.Usage, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		_, err = agent.Run(ctx, stream, cfg, []llm.Part{{Text: "task"}})
		if !errors.Is(err, context.DeadlineExceeded) || calls != 3 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		a := metrics.Finalize(time.Since(start)).Agents[0]
		want := agent.StreamMetrics{
			IdleAfterOutput: agent.StreamIdleMetrics{Count: 2, RetryWaitMs: wait + 300},
			Retries:         1, RetryWaitMs: wait + 300,
		}
		if a.Stream != want || a.Turns != 1 || a.ZeroUsageTurns != 1 || a.Turn1CacheHitRate != 0 {
			t.Fatalf("recovery and cancellation: %+v, want stream %+v", a, want)
		}
	})
}
