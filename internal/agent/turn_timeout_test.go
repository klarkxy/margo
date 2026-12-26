package agent

import (
	"context"
	"errors"
	"iter"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type trickleStreamer struct{ calls int }

func (s *trickleStreamer) Stream(ctx context.Context, _ llm.Request) iter.Seq2[llm.Event, error] {
	s.calls++
	return func(yield func(llm.Event, error) bool) {
		if !yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 12}}, nil) {
			return
		}
		if s.calls == 1 {
			time.Sleep(time.Minute)
			yield(llm.Event{}, &llm.StreamError{Code: "gateway_timeout"})
			return
		}
		ticker := time.NewTicker(17 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				yield(llm.Event{}, ctx.Err())
				return
			case <-ticker.C:
				if !yield(llm.Event{Kind: llm.EventTextDelta, Text: "."}, nil) {
					return
				}
			}
		}
	}
}

func TestTurnTimeoutCoversReplaysAndPreservesUsage(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			want := maxModelTurn
			parentTimeout := want + time.Minute
			if parentFirst {
				want = 3 * time.Minute
				parentTimeout = want
			}
			ctx, cancel := context.WithTimeout(t.Context(), parentTimeout)
			defer cancel()
			s := &trickleStreamer{}
			start := time.Now()
			res, err := Run(ctx, s, RunConfig{Model: "test"}, []llm.Part{{Text: "review"}})
			if s.calls != 2 || time.Since(start) != want || res.Usage.Output != 24 || res.Text != "" {
				t.Fatalf("calls=%d elapsed=%s result=%+v err=%v", s.calls, time.Since(start), res, err)
			}
			if parentFirst {
				if !errors.Is(err, context.DeadlineExceeded) || llm.IsFailoverEligibleError(err) {
					t.Fatalf("parent deadline changed: %v", err)
				}
			} else if !errors.Is(err, errModelTurnLimit) || !llm.IsFailoverEligibleError(err) || ctx.Err() != nil {
				t.Fatalf("turn deadline should permit switching models: %v, parent=%v", err, ctx.Err())
			}
		})
	}
}
