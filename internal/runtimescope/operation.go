package runtimescope

import "context"

type operationReleaseKey struct{}

// WithOperationRelease lets an opted-in management handler release the instance
// read lock once its own lifecycle gate has admitted the operation. The caller
// also runs the same idempotent release when the handler returns.
func WithOperationRelease(ctx context.Context, release func()) context.Context {
	return context.WithValue(ctx, operationReleaseKey{}, release)
}

func ReleaseOperation(ctx context.Context) {
	if release, ok := ctx.Value(operationReleaseKey{}).(func()); ok {
		release()
	}
}
