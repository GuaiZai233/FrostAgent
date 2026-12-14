package pluginpoc

import (
	"context"
	"errors"
	"time"

	"github.com/MoeForge/moejs"
)

const (
	jsBudget  = 32 << 20
	callLimit = 3 * time.Second
)

// A VM has one exclusive caller. There is no event loop, timer, importer or
// Node compatibility layer. CallFunction drains the synchronous Promise jobs.
type vm struct {
	*resourceMonitor
	rt       *moejs.Runtime
	dispatch moejs.Value
}

func newVM(ctx context.Context, source string) (v *vm, err error) {
	defer func() {
		if recover() != nil {
			v = nil
			err = ErrRuntime
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	program, err := moejs.CompileScriptWith("p6.js", source, moejs.CompileOptions{Context: ctx})
	if err != nil {
		return nil, safeError(ctx, err)
	}
	rt := moejs.NewRuntime(moejs.Options{DisableDynamicCode: true, MemoryLimit: jsBudget})
	v = &vm{resourceMonitor: new(resourceMonitor), rt: rt}
	base := rt.Stats().AllocatedBytes
	err = rt.RunContext(ctx, func(rt *moejs.Runtime) error {
		var e error
		v.dispatch, e = rt.RunScript(program)
		return e
	})
	if err != nil {
		return nil, safeError(ctx, err)
	}
	if rt.Stats().AllocatedBytes-base > jsBudget {
		return nil, ErrQuota
	}
	// The returned function can be the sole root of a closure between calls.
	// Register it for both paced and allocation-triggered live measurements.
	dispatch := v.dispatch
	rt.AddLiveRoots(func(add func(moejs.Value)) { add(dispatch) })
	rt.Realm().ReleaseScratch()
	if err := rt.RebaseAllocation(nil); err != nil {
		return nil, safeError(ctx, err)
	}
	return v, nil
}

func safeError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, moejs.ErrMemoryLimit) || errors.Is(err, ErrQuota) {
		return ErrQuota
	}
	return ErrRuntime
}

func wireValue(v moejs.Value) string { return boundedWireValue(v, maxWire) }

func boundedWireValue(v moejs.Value, limit int) string {
	if !v.IsString() || v.AsString().Len() > limit {
		return ""
	}
	return v.String()
}

type service func(context.Context, request) (string, error)

// Native functions are minted per invocation. Retaining an old JS closure
// cannot route a later request through a mutable "current call" global.
func (v *vm) call(parent context.Context, req request, serve service) (string, error) {
	return v.callBounded(parent, req, serve, maxWire, maxText)
}

func (v *vm) callBounded(parent context.Context, req request, serve service, wireLimit, resultLimit int) (out string, err error) {
	var started time.Time
	defer func() {
		if recover() != nil {
			out = ""
			err = ErrRuntime
		}
		// Sample only after rebase and panic mapping, still under the VM gate.
		if !started.IsZero() || req.Method == "start" {
			v.finish(started, err, v.rt.Stats())
		}
	}()
	ctx, cancel := context.WithTimeout(parent, callLimit)
	defer cancel()
	rt := v.rt
	// This VM only exchanges strings, not FromGo graphs. ReleaseCallData
	// would also reset charges between paced measurements, losing the
	// contribution of small requests. Drop scratch without erasing the budget.
	defer func() {
		rt.ClearInterrupt()
		rt.Realm().ReleaseScratch()
		if e := rt.RebaseAllocation(nil); e != nil && err == nil {
			out, err = "", safeError(ctx, e)
		}
	}()
	// MemoryLimit can remeasure live data. Also check cumulative charges at
	// every host entry and completion, even for short-lived JS allocations.
	base := rt.Stats().AllocatedBytes
	over := func() bool { return rt.Stats().AllocatedBytes-base > jsBudget }
	defer func() { serve = nil }()
	var res response
	err = rt.RunContext(ctx, func(rt *moejs.Runtime) error {
		// A canceled context or pending interrupt can prevent callback entry.
		if req.Method != "start" && req.Method != "stop" {
			started = v.begin()
		}
		send := rt.Function("bridge", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			var r request
			var data string
			var e error
			switch {
			case serve == nil:
				e = ErrDenied
			case ctx.Err() != nil:
				e = ctx.Err()
			case over():
				e = ErrQuota
			case len(args) != 1 || !decode(wireValue(args[0]), &r) || r.Version != 1 || r.ID != req.ID || len(r.Payload) > maxText:
				e = ErrInvalid
			default:
				data, e = serve(ctx, r)
			}
			return moejs.String(reply(req.ID, data, e)), nil
		})
		result, e := rt.CallFunction(v.dispatch, moejs.Undefined(), moejs.String(encode(req)), send)
		if e != nil {
			return e
		}
		state, value, ok := moejs.PromiseResult(result)
		if !ok {
			return ErrRuntime
		}
		if state == moejs.PromisePending {
			// No external producer exists. A pending promise owns this VM until
			// cancellation; do not leave a goroutine running JS after return.
			<-ctx.Done()
			return ctx.Err()
		}
		if state != moejs.PromiseFulfilled || !decodeBounded(boundedWireValue(value, wireLimit), &res, wireLimit) || res.Version != 1 || res.ID != req.ID || !res.OK || res.Error != nil || res.Data == nil || len(*res.Data) > resultLimit {
			return ErrRuntime
		}
		return nil
	})
	// Do not relabel a deadline, rejection or interrupt as a cumulative
	// allocation failure. This last check rejects output, not execution.
	if err != nil {
		return "", safeError(ctx, err)
	}
	if over() {
		return "", ErrQuota
	}
	return *res.Data, nil
}
