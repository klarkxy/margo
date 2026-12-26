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
		for {
			select {
			case <-ctx.Done():
				yield(Event{}, ctx.Err())
				return
			case <-timer.C:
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
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idle)
				if r.Keepalive {
					continue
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
				if !handle(r.Message, yield) || done() {
					return
				}
			}
		}
	}
}
