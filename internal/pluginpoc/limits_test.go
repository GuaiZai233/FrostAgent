//go:build pluginpoc

package pluginpoc

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/MoeForge/moejs"
)

func controlledVM(t *testing.T, source string) *vm {
	t.Helper()
	v, err := newVM(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

const transient = `for (let i=0;i<40;i++) new Uint8Array(1024*1024);`
const completed = `return JSON.stringify({protocolVersion:1,requestId:"test",ok:true,data:"end"});`

// Fixed, finite probes. Compare the raw engine with the adapter: an output
// rejection must not be mistaken for a VM interrupt at the allocation site.
func TestAllocationAccounting(t *testing.T) {
	for _, probe := range []struct {
		name, body string
		interrupt  bool
	}{
		{"retained", `const data=new Uint8Array(33*1024*1024);`, true},
		{"transient", transient, false},
	} {
		t.Run(probe.name, func(t *testing.T) {
			src := `(async()=>{` + probe.body + completed + `})`
			v := controlledVM(t, src)
			ctx, cancel := context.WithTimeout(t.Context(), callLimit)
			defer cancel()
			before := v.rt.Stats()
			start := time.Now()
			var reachedEnd bool
			err := v.rt.RunContext(ctx, func(rt *moejs.Runtime) error {
				p, err := rt.CallFunction(v.dispatch, moejs.Undefined())
				if err != nil {
					return err
				}
				state, result, ok := moejs.PromiseResult(p)
				reachedEnd = ok && state == moejs.PromiseFulfilled && strings.Contains(wireValue(result), `"data":"end"`)
				return nil
			})
			stats := v.rt.Stats()
			charged := stats.AllocatedBytes - before.AllocatedBytes
			hits := stats.MemoryLimitHits - before.MemoryLimitHits
			t.Logf("engine: memory interrupt=%t, hits=%d, charged=%d, reached end=%t, time=%v", errors.Is(err, moejs.ErrMemoryLimit), hits, charged, reachedEnd, time.Since(start))
			if probe.interrupt {
				if !errors.Is(err, moejs.ErrMemoryLimit) || hits == 0 || reachedEnd {
					t.Fatalf("expected memory interrupt: %v", err)
				}
			} else if err != nil || !reachedEnd || hits != 0 || charged <= jsBudget {
				t.Fatalf("re-evaluate pinned engine's cumulative allocation limitation: %v", err)
			}
			v = controlledVM(t, src)
			before = v.rt.Stats()
			start = time.Now()
			out, err := v.call(t.Context(), request{1, "test", "invoke", ""}, nil)
			stats = v.rt.Stats()
			t.Logf("adapter: err=%v hits=%d charged=%d time=%v", err, stats.MemoryLimitHits-before.MemoryLimitHits, stats.AllocatedBytes-before.AllocatedBytes, time.Since(start))
			if !errors.Is(err, ErrQuota) || out != "" {
				t.Fatalf("bad quota result %q %v", out, err)
			}
			r := v.Resources()
			if r.Busy || r.Calls != 1 || r.Failures != 1 || r.QuotaExceeded != 1 || r.Timeouts+r.Cancellations != 0 ||
				r.MemoryLimitHits != stats.MemoryLimitHits || (r.MemoryLimitHits > 0) != probe.interrupt ||
				r.LiveBytes != stats.LiveBytes || r.AllocatedBytes != stats.AllocatedBytes || r.MemoryLimitBytes != jsBudget {
				t.Fatalf("quota snapshot: %+v", r)
			}
		})
	}
}

func TestCumulativeOverageDoesNotMaskDeadline(t *testing.T) {
	v := controlledVM(t, `(async()=>{`+transient+`await new Promise(()=>{});})`)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	before := v.rt.Stats().AllocatedBytes
	if _, err := v.call(ctx, request{1, "test", "invoke", ""}, nil); !errors.Is(err, context.DeadlineExceeded) || v.rt.Stats().AllocatedBytes-before <= jsBudget {
		t.Fatalf("over-budget deadline: %v", err)
	}
	if r := v.Resources(); r.Calls != 1 || r.Timeouts != 1 || r.Failures != 1 || r.QuotaExceeded+r.Cancellations != 0 {
		t.Fatalf("deadline misclassified: %+v", r)
	}
}

func TestResourceSnapshotBeforeVMAdmission(t *testing.T) {
	v := controlledVM(t, `(async()=>{`+completed+`})`)
	req := request{1, "test", "invoke", ""}
	if _, err := v.call(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}
	before := *v.Resources()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	// Bypass the outer queue: RunContext must reject both before calling JS.
	for _, ctx := range []context.Context{canceled, expired} {
		if _, err := v.call(ctx, req, nil); err != ctx.Err() {
			t.Fatalf("got %v, want %v", err, ctx.Err())
		}
		if after := *v.Resources(); after != before {
			t.Errorf("%v changed snapshot before admission: %+v -> %+v", ctx.Err(), before, after)
		}
	}
}

func TestResourceSnapshotsDuringExecution(t *testing.T) {
	v := controlledVM(t, `(async wire=>{if(JSON.parse(wire).payload) throw Error();`+completed+`})`)
	if _, err := v.call(t.Context(), request{1, "test", "start", ""}, nil); err != nil {
		t.Fatal(err)
	}
	initial := v.Resources()
	if initial.Calls != 0 || initial.AllocatedBytes != v.rt.Stats().AllocatedBytes || initial.MemoryLimitBytes != jsBudget {
		t.Fatalf("startup snapshot: %+v", initial)
	}
	// Every second dispatch rejects. Readers must never see a partially
	// updated failure count or a memory sample from an unfinished dispatch.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 64 {
			_, _ = v.call(t.Context(), request{1, "test", "invoke", ""}, nil)
			_, _ = v.call(t.Context(), request{1, "test", "invoke", "fail"}, nil)
		}
	}()
	prev := initial
	for {
		r := v.Resources()
		if r.Calls < prev.Calls || r.Failures != r.Calls/2 || r.AllocatedBytes < prev.AllocatedBytes ||
			(r.Calls == prev.Calls && (r.AllocatedBytes != prev.AllocatedBytes || r.LastDurationMicros != prev.LastDurationMicros)) {
			t.Fatalf("inconsistent snapshot: %+v -> %+v", prev, r)
		}
		prev = r
		select {
		case <-done:
			if final := v.Resources(); final.Busy || final.Calls != 128 || final.Failures != 64 || final.AllocatedBytes != v.rt.Stats().AllocatedBytes {
				t.Fatalf("final snapshot: %+v", final)
			}
			return
		default:
			runtime.Gosched()
		}
	}
}

func TestResourceSnapshotAfterPanic(t *testing.T) {
	v := controlledVM(t, `(async(wire, send)=>{send(wire);`+completed+`})`)
	_, err := v.call(t.Context(), request{1, "test", "invoke", ""}, func(context.Context, request) (string, error) {
		panic("fixture")
	})
	r := v.Resources()
	if err != ErrRuntime || r.Busy || r.Calls != 1 || r.Failures != 1 || r.Timeouts+r.Cancellations+r.QuotaExceeded != 0 {
		t.Fatalf("panic mapping: %v %+v", err, r)
	}
}

func TestInterruptAndCallExpiry(t *testing.T) {
	for _, tc := range []struct{ name, work string }{
		{"loop", `while(true){}`}, {"pending", `await new Promise(()=>{});`},
	} {
		for _, stop := range []string{"cancel", "deadline"} {
			t.Run(tc.name+"/"+stop, func(t *testing.T) {
				// The next request consumes a retained callback. It must fail
				// closed, never using the old or the new request's authority.
				src := `let previous; (async(wire, send)=>{
				 if (previous) return JSON.stringify({protocolVersion:1,requestId:"next",ok:true,data:JSON.parse(previous(wire)).error.code});
				 previous=send; send(wire); ` + tc.work + ` send(wire);
				})`
				v := controlledVM(t, src)
				ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
				defer cancel()
				deadline, _ := ctx.Deadline()
				want := context.DeadlineExceeded
				entered := make(chan struct{})
				done := make(chan error, 1)
				calls := 0
				serve := func(context.Context, request) (string, error) {
					calls++
					if calls == 1 {
						close(entered)
					}
					return "", nil
				}
				go func() { _, err := v.call(ctx, request{1, "test", "demo.echo", ""}, serve); done <- err }()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("did not enter JS")
				}
				if stop == "cancel" {
					want = context.Canceled
					deadline = time.Now()
					cancel()
				}
				select {
				case err := <-done:
					elapsed := time.Since(deadline)
					t.Logf("from %s to VM exit: %v", stop, elapsed)
					if !errors.Is(err, want) || elapsed > time.Second || v.rt.Stats().PendingJobs != 0 {
						t.Fatalf("interrupt: %v", err)
					}
				case <-time.After(time.Until(deadline) + time.Second):
					t.Fatal("VM did not exit")
				}
				data, err := v.call(t.Context(), request{1, "next", "demo.echo", ""}, serve)
				if data != "permission_denied" || err != nil || calls != 1 {
					t.Fatalf("expired callback: %q %v calls=%d", data, err, calls)
				}
			})
		}
	}
}

func TestExceptionIsolationAndFailedTeardown(t *testing.T) {
	var a, b toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	ctx := scopeContext(t.Context(), s)
	good := load(t, &a, config(s), Permissions{true, true}, receiptScript)
	if _, err := start(ctx, &b, config(s), Permissions{Echo: true}, `(async()=>{throw Error("fixture")})`); !errors.Is(err, ErrRuntime) {
		t.Fatal(err)
	}
	bad, err := start(ctx, &b, config(s), Permissions{Echo: true}, `(async(wire)=>{
	 if(JSON.parse(wire).method!=="start")throw Error("fixture");
	 return JSON.stringify({protocolVersion:1,requestId:"start",ok:true,data:"echo"});
	})`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(ctx, &b, nil, `{"text":"ok"}`); err != ErrRuntime {
		t.Fatal(err)
	}
	if bad.Close() != ErrRuntime || bad.session.vm != nil {
		t.Fatal("bad teardown")
	}
	if _, snapshot := b.Snapshot(ctx, nil); snapshot.Has(ToolName) {
		t.Fatal("leaked tool")
	}
	if _, err := invoke(ctx, &a, nil, `{"text":"ok"}`); err != nil || len(good.receipts) != 1 {
		t.Fatal("neighbor unavailable")
	}
}
