package readlimit

import (
	"context"
	"sync/atomic"
)

type leaseKey struct{}

type lease struct {
	refs    atomic.Int32
	release func()
}

func (l *lease) drop() {
	if l.refs.Add(-1) == 0 {
		l.release()
	}
}

// Bind lets a loader retain a permit after its caller stops waiting.
func Bind(ctx context.Context, release func()) (context.Context, func()) {
	l := &lease{release: release}
	l.refs.Store(1)
	return context.WithValue(ctx, leaseKey{}, l), l.drop
}

func Retain(ctx context.Context) func() {
	if l, ok := ctx.Value(leaseKey{}).(*lease); ok {
		l.refs.Add(1)
		return l.drop
	}
	return nil
}
