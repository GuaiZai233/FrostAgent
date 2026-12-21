package core

import "context"

type rawToolResultKey struct{}

// WithRawToolResultReceiver observes the logical response before presentation.
func WithRawToolResultReceiver(ctx context.Context, receive func(string)) context.Context {
	return context.WithValue(ctx, rawToolResultKey{}, receive)
}

func CaptureRawToolResult(ctx context.Context, raw string) {
	if receive, ok := ctx.Value(rawToolResultKey{}).(func(string)); ok {
		receive(raw)
	}
}

type toolHistoryRestrictionKey struct{}

// WithToolHistoryRestrictionReceiver observes failures reported by executors
// that return a formatted reply without a Go error.
func WithToolHistoryRestrictionReceiver(ctx context.Context, receive func()) context.Context {
	return context.WithValue(ctx, toolHistoryRestrictionKey{}, receive)
}

func RestrictToolHistory(ctx context.Context) {
	if receive, ok := ctx.Value(toolHistoryRestrictionKey{}).(func()); ok {
		receive()
	}
}

type toolHistoryModelPrivateKey struct{}

// WithToolHistoryModelPrivateReceiver observes executors that allow only the
// current turn to see their result and require the archived model-facing copy
// to be replaced by a fixed notice.
func WithToolHistoryModelPrivateReceiver(ctx context.Context, receive func()) context.Context {
	return context.WithValue(ctx, toolHistoryModelPrivateKey{}, receive)
}

func MarkToolHistoryModelPrivate(ctx context.Context) {
	if receive, ok := ctx.Value(toolHistoryModelPrivateKey{}).(func()); ok {
		receive()
	}
}
