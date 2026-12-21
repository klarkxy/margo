package readlimit

import (
	"context"
	"sync/atomic"
)

type singleKey struct{}

// WithSinglePermit marks a structured single-file call already admitted by
// the host. It uses the same preparation path as a multi-file coordinator.
func WithSinglePermit(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleKey{}, true)
}

func AcquireFile(ctx context.Context, count int) (func(), error) {
	if count == 1 && ctx.Value(singleKey{}) == true {
		return func() {}, ctx.Err()
	}
	return Acquire(ctx)
}

type observerKey struct{}

func Observe(ctx context.Context, record func(hit bool)) context.Context {
	return context.WithValue(ctx, observerKey{}, record)
}

func Record(ctx context.Context, hit bool) {
	if record, ok := ctx.Value(observerKey{}).(func(bool)); ok {
		record(hit)
	}
}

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
	if ctx.Value(singleKey{}) == true && ctx.Value(leaseKey{}) != nil {
		return ctx, release
	}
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
