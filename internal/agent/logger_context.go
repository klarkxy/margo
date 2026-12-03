package agent

import "context"

// loggerContextKey is the private key under which a Logger is stored in a
// context.
type loggerContextKey struct{}

// WithLogger returns a copy of ctx that carries the given logger. Tools that
// run inside an agent turn can find it with LoggerFromContext.
func WithLogger(ctx context.Context, logger Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, loggerContextKey{}, logger)
}

// LoggerFromContext returns the logger carried by ctx, or nil when the
// context carries none.
func LoggerFromContext(ctx context.Context) Logger {
	if ctx == nil {
		return nil
	}
	logger, _ := ctx.Value(loggerContextKey{}).(Logger)
	return logger
}
