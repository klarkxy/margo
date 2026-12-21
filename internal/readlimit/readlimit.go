// Package readlimit shares leaf read capacity across reviews and nested tools.
package readlimit

import (
	"container/list"
	"context"
	"sync"
)

const (
	RoundLimit  = 4
	globalLimit = 2 * RoundLimit
)

type reviewKey struct{}
type review struct{ active, limit int }

type waiter struct {
	review *review
	ready  chan struct{}
}

var pool struct {
	sync.Mutex
	active int
	queue  list.List
}

// WithLimit shares a review limit with descendants. The outermost limit wins.
func WithLimit(ctx context.Context, n int) context.Context {
	if ctx.Value(reviewKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, reviewKey{}, &review{limit: max(1, n)})
}

// Acquire reserves one leaf until release. Unscoped callers share the global cap.
func Acquire(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, _ := ctx.Value(reviewKey{}).(*review)
	w := waiter{review: r, ready: make(chan struct{})}
	pool.Lock()
	e := pool.queue.PushBack(w)
	grant()
	pool.Unlock()

	release = func() {
		pool.Lock()
		pool.active--
		if r != nil {
			r.active--
		}
		grant()
		pool.Unlock()
	}
	select {
	case <-w.ready:
	case <-ctx.Done():
		pool.Lock()
		pool.queue.Remove(e)
		pool.Unlock()
		select {
		case <-w.ready:
			release()
		default:
		}
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Under pool.Lock, grant in FIFO order among reviews with available capacity.
func grant() {
	for e := pool.queue.Front(); e != nil && pool.active < globalLimit; {
		next := e.Next()
		w := e.Value.(waiter)
		if w.review == nil || w.review.active < w.review.limit {
			pool.queue.Remove(e)
			pool.active++
			if w.review != nil {
				w.review.active++
			}
			close(w.ready)
		}
		e = next
	}
}
