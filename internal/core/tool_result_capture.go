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
