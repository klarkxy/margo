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
		ch := sseMessages(resp.Body)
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
						yield(Event{}, &StreamClosedError{})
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
					yield(Event{}, &StreamClosedError{Err: r.Err})
					return
				}
				if !handle(r.Message, yield) {
					return
				}
			}
		}
	}
}

var errStreamEvent = errors.New("stream event error")
