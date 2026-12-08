package main

import (
	"context"
	"testing"
	"time"

	trayapp "github.com/klarkxy/margo/internal/tray"
)

func TestPollRefreshRediscoversAfterProbeTimeout(t *testing.T) {
	for _, exiting := range []bool{false, true} {
		ctx, stop := context.WithCancel(context.Background())
		refreshes, discoveries := 0, 0
		refresh := func(ctx context.Context) ([]trayapp.Event, error) {
			refreshes++
			if refreshes == 1 {
				probe, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
				if exiting {
					stop()
				}
				return nil, probe.Err()
			}
			if ctx.Err() != nil {
				t.Fatalf("replacement refresh used an expired context: %v", ctx.Err())
			}
			return []trayapp.Event{trayapp.EventReviewError{}}, nil
		}
		events := pollRefresh(ctx, refresh, func(ctx context.Context) error {
			discoveries++
			if ctx.Err() != nil {
				t.Fatalf("rediscovery used an expired context: %v", ctx.Err())
			}
			return nil
		})
		stop()
		if exiting {
			if refreshes != 1 || discoveries != 0 {
				t.Fatalf("rediscovered during shutdown: refreshes=%d discoveries=%d", refreshes, discoveries)
			}
		} else if refreshes != 2 || discoveries != 1 || len(events) != 1 {
			t.Fatalf("failed to retry after timeout: refreshes=%d discoveries=%d events=%v", refreshes, discoveries, events)
		}
	}
}
