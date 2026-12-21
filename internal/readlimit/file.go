package readlimit

import "context"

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
