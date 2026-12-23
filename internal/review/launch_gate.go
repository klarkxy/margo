package review

import (
	"context"
	"sync"
)

// launchGate serializes initial request dispatch across fan-out workers in a
// review (direction reviewers and recheck) so the first worker warms the
// prompt cache on the home endpoint before siblings fire.
//
// Deadlock invariant: callers MUST acquire launchGate BEFORE acquiring a
// WorkerPool slot so queued workers never hold pool capacity, and MUST
// defer release() so errors, panics, and spilled overflow slots always
// release the gate promptly.
type launchGate struct {
	ch chan struct{}
}

func newLaunchGate() *launchGate {
	return &launchGate{ch: make(chan struct{}, 1)}
}

// Acquire blocks until the gate token is obtained or ctx is canceled.
// The returned release function is idempotent (guarded by sync.Once).
func (g *launchGate) Acquire(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case g.ch <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.ch
		})
	}, nil
}
