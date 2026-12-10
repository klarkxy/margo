package engine

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
)

func TestShutdownGraceExpiresForStuckRunningAttempt(t *testing.T) {
	_, bgCancel := context.WithCancel(context.Background())
	_, pubCancel := context.WithCancel(context.Background())
	defer bgCancel()
	defer pubCancel()

	key := state.PRKey{Owner: "acme", Repo: "app", Number: 1}
	canceled := make(chan struct{}, 1)
	e := &Engine{
		clock:         newFakeClock(),
		events:        make(chan func(), 16),
		loopDone:      make(chan struct{}),
		bgCancel:      bgCancel,
		pubCancel:     pubCancel,
		shutdownGrace: 30 * time.Millisecond,
		prs: map[state.PRKey]*prState{
			key: {
				running: &runningAttempt{
					cancel: func() {
						select {
						case canceled <- struct{}{}:
						default:
						}
					},
				},
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go e.loop(ctx)

	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("expected running attempt cancel to be invoked on shutdown")
	}
	select {
	case <-e.loopDone:
	case <-time.After(time.Second):
		t.Fatal("expected engine loop to exit once shutdown grace expires")
	}
}
