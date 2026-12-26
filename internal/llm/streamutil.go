package llm

import (
	"context"
	"errors"
	"net/http"
	"time"
)

func iterateSSE(ctx context.Context, resp *http.Response, idle time.Duration, done func() bool, handle func(sseMessage, func(Event, error) bool) bool) func(func(Event, error) bool) {
	return func(yield func(Event, error) bool) {
		defer resp.Body.Close()
		stop := make(chan struct{})
		defer close(stop)
		ch := sseMessages(resp.Body, stop)
		timer := time.NewTimer(idle)
		defer timer.Stop()
		// Gateways can stream pings, empty chunks or accounting events long
		// after generation stalls. Only model output extends the idle window.
		emit := func(ev Event, err error) bool {
			if err == nil && streamProgress(ev) {
				timer.Reset(idle)
			}
			return yield(ev, err)
		}
		for {
			select {
			case <-ctx.Done():
				yield(Event{}, ctx.Err())
				return
			case <-timer.C:
				if err := ctx.Err(); err != nil {
					yield(Event{}, err)
					return
				}
				yield(Event{}, &StreamIdleError{Idle: idle})
				return
			case r, ok := <-ch:
				if !ok {
					if !done() {
						if err := ctx.Err(); err != nil {
							yield(Event{}, err)
							return
						}
						yield(Event{}, &StreamClosedError{Truncated: true})
					}
					return
				}
				if r.Err != nil {
					if err := ctx.Err(); err != nil {
						yield(Event{}, err)
						return
					}
					if errors.Is(r.Err, context.Canceled) || errors.Is(r.Err, context.DeadlineExceeded) {
						yield(Event{}, r.Err)
						return
					}
					yield(Event{}, &StreamClosedError{Err: r.Err, Truncated: true})
					return
				}
				// A proxy may leave the connection open after the terminal
				// event. Do not report a second, spurious EOF or idle error.
				if !handle(r.Message, emit) || done() {
					return
				}
			}
		}
	}
}

func streamProgress(ev Event) bool {
	switch ev.Kind {
	case EventTextDelta:
		return ev.Text != ""
	case EventReasoningDelta:
		b := ev.Reasoning
		return ev.Text != "" || b != nil && (b.TextDelta != "" || b.SignatureDelta != "" ||
			b.Text != "" || b.Signature != "" || b.EncryptedContent != "")
	case EventToolCallArgsDelta:
		return ev.ToolCall != nil && ev.ToolCall.Args != ""
	case EventToolCallStart, EventToolCallEnd:
		return ev.ToolCall != nil && (ev.ToolCall.Args != "" || ev.ToolCall.Name != "" || ev.ToolCall.ID != "")
	}
	return false
}
