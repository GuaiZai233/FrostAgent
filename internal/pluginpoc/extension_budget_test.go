//go:build plugins

package pluginpoc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestServiceBudgetRequiresBinding(t *testing.T) {
	h := newExtensionHarness(t, nil)
	var calls atomic.Int64
	provider := extensionCountingProvider(&calls)
	if err := h.manager.Register(t.Context(), provider, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, provider.ID, pluginlife.Active)
	var run atomic.Pointer[pluginlife.Run]
	consumer := pluginlife.Definition{
		ID: "fixture-caller", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{"balance"},
		Activate:         func(_ context.Context, r *pluginlife.Run) error { run.Store(r); return nil },
	}
	if err := h.manager.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, consumer.ID, pluginlife.Active)
	// A consumer with a typed binder may also depend on plain JSON services.
	// The presence of the binder alone must not raise their limits.
	b := &extensionBridge{ext: &Extension{
		run: run.Load(), spec: ExtensionSpec{RequiresServices: consumer.RequiresServices},
		bindDependency: func(context.Context, *pluginlife.Run, string) (ExtensionClient, error) { return nil, nil },
	}}
	payload := encode(extensionServicePayload{Service: "balance", Operation: "query", Input: encode(strings.Repeat("x", maxText))})
	if _, err := b.serveService(t.Context(), payload); !errors.Is(err, ErrQuota) || calls.Load() != 0 {
		t.Fatalf("oversized unbound dependency reached provider: %v", err)
	}
	if sessionLimits.result != 32<<10 || maxDispatchPayload != 96<<10 || maxText != 4096 || jsBudget != 32<<20 {
		t.Fatal("ordinary plugin budgets changed")
	}
}

func TestExtensionExecutionBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b executionBudget
		ctx := b.start(t.Context(), callLimit)
		defer b.close()
		for i := 1; i <= 2; i++ {
			time.Sleep(time.Second)
			wait, resume := b.scope(ctx, true)
			time.Sleep(4 * time.Second)
			if wait.Err() != nil {
				t.Fatal("I/O spent the VM budget")
			}
			resume()
			callback, release := b.scope(ctx, false)
			deadline, ok := callback.Deadline()
			release()
			if !ok || time.Until(deadline) != time.Duration(3-i)*time.Second {
				t.Fatalf("wrong remaining callback budget after wait %d: %s", i, time.Until(deadline))
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), errExecutionLimit) {
			t.Fatal("successive waits reset the execution limit")
		}
		late, resume := b.scope(ctx, true)
		resume()
		if late.Err() == nil {
			t.Fatal("exhausted budget resumed")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var b executionBudget
		live := b.start(parent, callLimit)
		defer b.close()
		wait, resume := b.scope(live, true)
		defer resume()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if !errors.Is(wait.Err(), context.DeadlineExceeded) {
			t.Fatal("pausing the VM also paused the caller deadline")
		}
	})
}

func TestExtensionExecutionInterrupt(t *testing.T) {
	v, err := newVM(t.Context(), `(async raw => {
		const r = JSON.parse(raw);
		if (r.payload === 'busy') { for (;;) {} }
		if (r.payload === 'pending') await new Promise(() => {});
		return JSON.stringify({protocolVersion:1, requestId:r.requestId, ok:true, data:'ok'});
	})`)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"busy", "pending"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			b := &extensionBridge{typed: true, ext: &Extension{}}
			start := time.Now()
			out, err := b.dispatch(ctx, v, request{1, "1", "service", mode}, sessionLimits)
			if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || out != "" || time.Since(start) < 2900*time.Millisecond {
				t.Fatalf("VM did not enforce a separate execution timeout: %v (%s)", err, time.Since(start))
			}
			if stats := v.Resources(); stats.Timeouts == 0 || stats.Cancellations != 0 {
				t.Fatal("execution timeout counted as a caller cancellation")
			}
			b = &extensionBridge{typed: true, ext: &Extension{}}
			out, err = b.dispatch(ctx, v, request{1, "2", "service", "next"}, sessionLimits)
			if err != nil || out != "ok" || v.rt.Stats().PendingJobs != 0 {
				t.Fatalf("VM not reusable after timeout: %v", err)
			}
		})
	}
}

func TestExtensionHostStringBudget(t *testing.T) {
	for _, mode := range []string{"replies", "transient", "inputs"} {
		t.Run(mode, func(t *testing.T) {
			v, err := newVM(t.Context(), `(() => {
				const kept = [];
				return async (raw, send) => {
					if (raw.length > 4096) kept.push(raw);
					else for (let i = 0; i < 70; i++) {
						const reply = send(raw);
						if (raw.includes('replies')) kept.push(reply);
					}
					return JSON.stringify({protocolVersion:1, requestId:'1', ok:true, data:'done'});
				};
			})()`)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Repeat("x", 500<<10)
			serve := func(context.Context, request) (string, error) { return text, nil }
			payload, attempts := mode, 1
			if mode == "inputs" {
				// One non-ASCII character makes the entire string wide in JS.
				payload, attempts = text+"雨", 35
			}
			for range attempts {
				out, err := v.call(t.Context(), request{1, "1", "service.call", payload}, serve)
				if errors.Is(err, ErrQuota) && out == "" {
					return
				}
				if err != nil || out != "done" {
					t.Fatalf("unexpected VM failure: %v", err)
				}
			}
			t.Fatalf("host strings escaped the VM budget: allocated=%d live=%d", v.rt.Stats().AllocatedBytes, v.rt.Realm().MeasureLive(nil))
		})
	}
}

func TestServiceHTTPBudgetIsolation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, strings.Repeat("x", (32<<10)+1))
	}))
	defer server.Close()
	if _, err := NewServiceHTTPCall(context.Background(), server.URL); !errors.Is(err, ErrInvalid) {
		t.Fatal("unbounded service transport accepted")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, capabilityScopeKey{}, CapabilityScope{RequestID: "fixture"})
	ordinary, err := NewHTTPCall(ctx, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ordinary.Close()
	if ordinary.timeout != 10*time.Second || ordinary.maxUpload != 96<<10 || ordinary.maxResponse != 32<<10 {
		t.Fatal("ordinary transport gained service budgets")
	}
	request := CapabilityRequest{Capability: "network.http", Operation: "request", Input: `{"token":"fixture","method":"POST","url":"` + server.URL + `"}`}
	if out, err := ordinary.Call(ctx, request); !errors.Is(err, ErrQuota) || out != "" {
		t.Fatalf("oversized ordinary response: %v", err)
	}
	service, err := NewServiceHTTPCall(ctx, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	var inspected int64
	service.ObserveFailure = func(_ int, body io.Reader, _ error) { inspected, _ = io.Copy(io.Discard, body) }
	request.Input = strings.Replace(request.Input, server.URL, server.URL+"/error", 1)
	out, err := service.Call(ctx, request)
	if err != nil || inspected != 32<<10 || !strings.Contains(out, `"body":""`) {
		t.Fatalf("failure classification leaked or changed size: %v bytes=%d", err, inspected)
	}
}
