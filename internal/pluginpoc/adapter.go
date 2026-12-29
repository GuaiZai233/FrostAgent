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

// A pausable timer cancels the dispatch with a cause, not a context deadline.
// Classify it before sampling the VM's timeout and cancellation counters.
var errExecutionLimit = errors.New("execution limit")

func safeError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		if context.Cause(ctx) == errExecutionLimit {
			return context.DeadlineExceeded
		}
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

// moejs.String retains host text without charging the realm. A non-ASCII
// wire also needs UTF-16 storage when read. Account for both before handing
// the value to JS, including when a guest keeps the raw wire without parsing.
func hostWireString(realm *moejs.Realm, wire string) (moejs.Value, error) {
	value := moejs.String(wire)
	charge := len(wire)
	if units := value.AsString().Len(); units != len(wire) {
		charge += 2 * units
	}
	if err := realm.ChargeMemory(charge); err != nil {
		return moejs.Undefined(), err
	}
	return value, nil
}

func typedArrayBytes(v moejs.Value) ([]byte, bool) {
	if !v.IsObject() {
		return nil, false
	}
	elems, ok := v.AsObject().TypedArrayElements()
	if !ok {
		return nil, false
	}
	data, ok := elems.([]byte)
	return data, ok
}

type service func(context.Context, request) (string, error)

// byteService carries one call-scoped native typed-array transfer. handled is
// false for the ordinary text methods, keeping their wire limits unchanged.
type byteService func(context.Context, request, []byte, bool) (out []byte, binary, handled bool, err error)

// errByteBridge is the generic JS exception for a rejected binary bridge
// request; serveBytes already recorded the safe host rejection.
var errByteBridge = errors.New("")

// Native functions are minted per invocation. Retaining an old JS closure
// cannot route a later request through a mutable "current call" global.
func (v *vm) call(parent context.Context, req request, serve service) (string, error) {
	return v.callBounded(parent, req, serve, maxWire, maxText)
}

func (v *vm) callBounded(parent context.Context, req request, serve service, wireLimit, resultLimit int) (string, error) {
	return v.callBoundedWithBytes(parent, req, serve, nil, wireLimit, resultLimit)
}

func (v *vm) callBoundedWithBytes(parent context.Context, req request, serve service, bytes byteService, wireLimit, resultLimit int) (string, error) {
	ctx, cancel := context.WithTimeout(parent, callLimit)
	defer cancel()
	return v.runDispatch(ctx, req, serve, bytes, dispatchLimits{wireLimit, resultLimit}, 0)
}

// The caller owns the interrupt context for the entire synchronous dispatch.
func (v *vm) runDispatch(ctx context.Context, req request, serve service, bytes byteService, limits dispatchLimits, serviceInput int) (out string, err error) {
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
	rt := v.rt
	// This VM exchanges strings and call-scoped typed arrays, not FromGo
	// graphs. ReleaseCallData would also reset charges between paced
	// measurements, losing the contribution of small requests. Drop scratch
	// without erasing the budget.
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
	defer func() { serve = nil; bytes = nil }()
	// Only a service.call may carry a larger envelope. The extension bridge
	// checks the declared dependency and its typed binding before decoding input.
	requestLimit := maxWire
	if serviceInput > maxText {
		requestLimit = 2*serviceInput + 256
	}
	var res response
	err = rt.RunContext(ctx, func(rt *moejs.Runtime) error {
		// A canceled context or pending interrupt can prevent callback entry.
		if req.Method != "start" && req.Method != "stop" {
			started = v.begin()
		}
		send := rt.Function("bridge", 1, func(realm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			var r request
			var data string
			var input []byte
			var hasInput bool
			var e error
			switch {
			case serve == nil:
				e = ErrDenied
			case ctx.Err() != nil:
				e = ctx.Err()
			case over():
				e = ErrQuota
			case len(args) < 1 || len(args) > 2 || (len(args) == 2 && bytes == nil) ||
				!args[0].IsString() || args[0].AsString().Len() > requestLimit:
				e = ErrInvalid
			default:
				if len(args) == 2 {
					input, hasInput = typedArrayBytes(args[1])
					if !hasInput {
						e = ErrInvalid
					}
				}
				if e == nil {
					wire := boundedWireValue(args[0], requestLimit)
					if !decodeBounded(wire, &r, requestLimit) || r.Version != 1 || r.ID != req.ID {
						e = ErrInvalid
					} else if len(wire) > maxWire || len(r.Payload) > maxText {
						if r.Method != "service.call" || hasInput || len(r.Payload) <= maxText || len(r.Payload) > serviceInput {
							e = ErrInvalid
						}
					}
				}
			}
			if e == nil {
				if bytes != nil {
					var outBytes []byte
					var binary, handled bool
					outBytes, binary, handled, e = bytes(ctx, r, input, hasInput)
					if handled {
						if !binary {
							return hostWireString(realm, reply(req.ID, string(outBytes), e))
						}
						if e != nil {
							return moejs.Undefined(), errByteBridge
						}
						if chargeErr := realm.ChargeMemory(len(outBytes)); chargeErr != nil {
							return moejs.Undefined(), chargeErr
						}
						obj, newErr := realm.NewUint8Array(outBytes, nil)
						if newErr != nil {
							return moejs.Undefined(), newErr
						}
						value, convErr := realm.FromGo(obj)
						if convErr != nil {
							return moejs.Undefined(), convErr
						}
						return value, nil
					}
					if hasInput {
						e = ErrInvalid
					} else {
						data, e = serve(ctx, r)
					}
				} else if hasInput {
					e = ErrDenied
				} else {
					data, e = serve(ctx, r)
				}
			}
			return hostWireString(realm, reply(req.ID, data, e))
		})
		input, e := hostWireString(rt.Realm(), encode(req))
		if e != nil {
			return e
		}
		result, e := rt.CallFunction(v.dispatch, moejs.Undefined(), input, send)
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
		if state != moejs.PromiseFulfilled || !decodeBounded(boundedWireValue(value, limits.wire), &res, limits.wire) || res.Version != 1 || res.ID != req.ID || !res.OK || res.Error != nil || res.Data == nil || len(*res.Data) > limits.result {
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
