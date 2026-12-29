//go:build plugins

package pluginpoc

import (
	"context"
	"time"
)

// Only a host-bound service can use these budgets. The individual capability
// envelopes, error bodies, SSE framing and VM allocation budget are unchanged.
const (
	serviceInputLimit  = 1 << 20
	serviceResultLimit = 512 << 10
)

// The dispatch gate serializes every pause and resume. The timer callback
// touches only the cancel function of this invocation, never the VM itself.
type executionBudget struct {
	until  time.Time
	timer  *time.Timer
	cancel context.CancelCauseFunc
}

func (b *executionBudget) start(parent context.Context, limit time.Duration) context.Context {
	ctx, cancel := context.WithCancelCause(parent)
	b.cancel = cancel
	b.until = time.Now().Add(limit)
	b.timer = time.AfterFunc(limit, func() { cancel(errExecutionLimit) })
	return ctx
}

func (b *executionBudget) close() {
	b.timer.Stop()
	b.cancel(context.Canceled)
}

// Only synchronous I/O waits in a trusted binding can pause the clock. The
// parent deadline and revocation stay live. Other callbacks see the remaining
// execution deadline, not a fresh callLimit for every fragment.
func (b *executionBudget) scope(ctx context.Context, wait bool) (context.Context, func()) {
	if b == nil {
		return ctx, func() {}
	}
	if !wait {
		return context.WithDeadline(ctx, b.until)
	}
	remaining := time.Until(b.until)
	if remaining <= 0 || !b.timer.Stop() {
		b.cancel(errExecutionLimit)
		return ctx, func() {}
	}
	return ctx, func() {
		b.until = time.Now().Add(remaining)
		b.timer.Reset(remaining)
	}
}

func (b *extensionBridge) dispatch(ctx context.Context, vm *vm, req request, limits dispatchLimits) (string, error) {
	if b == nil {
		return vm.callBounded(ctx, req, nil, limits.wire, limits.result)
	}
	if !b.typed && b.ext.bindDependency == nil {
		return vm.callBoundedWithBytes(ctx, req, b.serve, b.serveBytes, limits.wire, limits.result)
	}
	if b.typed {
		// The result is nested as a JSON string inside the response envelope.
		limits = dispatchLimits{wire: 2*serviceResultLimit + 256, result: serviceResultLimit}
	}
	// A pull stream and repeated service calls share a single wall-clock
	// deadline. The provider supplies its configured request timeout.
	serviceInput := 0
	if b.ext.bindDependency != nil {
		serviceInput = serviceInputLimit
	}
	if _, ok := ctx.Deadline(); !ok || !b.typed {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
	}
	b.budget = new(executionBudget)
	live := b.budget.start(ctx, callLimit)
	defer b.budget.close()
	out, err := vm.runDispatch(live, req, b.serve, b.serveBytes, limits, serviceInput)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if context.Cause(live) == errExecutionLimit || !time.Now().Before(b.budget.until) {
		return "", context.DeadlineExceeded
	}
	return out, err
}
