package pluginpoc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Controlled fixture only: a second capability records a bounded, payload-free
// receipt. It is never declared by the repository echo example.
const receiptScript = `(async (wire,send)=>{
 const r=JSON.parse(wire);
 if(r.method==='invoke') {
  r.method='demo.receipt';
  return send(JSON.stringify(r));
 }
 return JSON.stringify({protocolVersion:1,requestId:r.requestId,ok:true,data:r.method==='start'?'echo':'disposed'});
})`

type identityKey struct{}

func config(s Scope) Config {
	return Config{Instance: s.Instance, Generation: 1, Grants: map[Scope]Permissions{s: {Echo: true, Receipt: true}}, Resolve: func(ctx context.Context) (Scope, bool) { v, ok := ctx.Value(identityKey{}).(Scope); return v, ok }}
}
func scopeContext(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, identityKey{}, s)
}
func load(t *testing.T, reg *toolruntime.Registry, cfg Config, declared Permissions, src string) *Runtime {
	t.Helper()
	r, err := start(t.Context(), reg, cfg, declared, src)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}
func invoke(ctx context.Context, reg *toolruntime.Registry, allow toolruntime.Policy, args string) (string, error) {
	ctx, s := reg.Snapshot(ctx, allow)
	i, ok := s.Bind(core.ToolCall{ID: "shared-model-id", Function: core.ToolCallFunction{Name: ToolName, Arguments: args}})
	if !ok {
		return "", toolruntime.ErrUnavailable
	}
	result, err := i.Execute(ctx)
	return result.Content, err
}

func TestReceiptConcurrentIsolation(t *testing.T) {
	var wg sync.WaitGroup
	for _, instance := range []string{"first", "second"} {
		a := Scope{instance, "actor-a", "session-a", 1}
		b := Scope{instance, "actor-b", "session-b", 1}
		cfg := config(a)
		cfg.Grants[b] = cfg.Grants[a]
		reg := new(toolruntime.Registry)
		r := load(t, reg, cfg, Permissions{true, true}, receiptScript)
		for n := range 24 {
			s := []Scope{a, b}[n%2]
			wg.Go(func() {
				id, err := invoke(scopeContext(t.Context(), s), reg, nil, `{"text":"ok"}`)
				if err != nil {
					t.Error(err)
					return
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				index, err := strconv.Atoi(id)
				if err != nil || index < 1 || index > len(r.receipts) || r.receipts[index-1] != (receipt{s, r.handle.ID(), r.owner, id}) {
					t.Errorf("scope crossed for call %q", id)
				}
			})
		}
	}
	wg.Wait()
}

func TestReceiptInvalidatedBeforeCommit(t *testing.T) {
	for _, cause := range []string{"cancel", "epoch", "grant", "registration", "close", "policy"} {
		t.Run(cause, func(t *testing.T) {
			var reg toolruntime.Registry
			s := Scope{"instance", "actor", "session", 1}
			var stale atomic.Bool
			cfg := config(s)
			original := cfg.Resolve
			cfg.Resolve = func(ctx context.Context) (Scope, bool) {
				live, ok := original(ctx)
				if stale.Load() {
					live.Epoch++
				}
				return live, ok
			}
			r := load(t, &reg, cfg, Permissions{true, true}, receiptScript)
			ctx, cancel := context.WithCancel(scopeContext(t.Context(), s))
			defer cancel()
			if _, err := invoke(ctx, &reg, nil, `{"text":"ok"}`); err != nil {
				t.Fatal(err)
			}
			// Pause inside P1's policy recheck on the native bridge callback, not
			// before admission. No registration or runtime lock spans the callback.
			entered, resume := make(chan struct{}), make(chan struct{})
			policy := func(context.Context, string) bool {
				r.mu.Lock()
				running := r.cancel != nil
				r.mu.Unlock()
				if !running {
					return true
				}
				close(entered)
				<-resume
				return cause != "policy"
			}
			done := make(chan error, 1)
			go func() { _, err := invoke(ctx, &reg, policy, `{"text":"ok"}`); done <- err }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(resume)
				t.Fatal("bridge did not enter")
			}
			switch cause {
			case "cancel":
				cancel()
			case "epoch":
				stale.Store(true)
			case "grant":
				r.Revoke(s)
			case "registration":
				r.handle.Dispose()
			case "close":
				go r.Close()
				<-r.stopped
			}
			close(resume)
			if err := <-done; err == nil {
				t.Fatal("invalidated operation succeeded")
			}
			if err := r.Close(); err != nil || len(r.receipts) != 1 || r.receipts[0].Call != "1" {
				t.Fatalf("audit after close: %v %v", r.receipts, err)
			}
		})
	}
}

func TestHostRejectsMissingAuthority(t *testing.T) {
	s := Scope{"instance", "actor", "session", 1}
	for _, missing := range []string{"declaration", "grant", "scope", "actor", "instance", "generation", "identity", "tool", "input"} {
		t.Run(missing, func(t *testing.T) {
			var reg toolruntime.Registry
			cfg := config(s)
			declared := Permissions{true, true}
			live := s
			args := `{"text":"ok"}`
			switch missing {
			case "declaration":
				declared.Receipt = false
			case "grant":
				cfg.Grants[s] = Permissions{Echo: true}
			case "scope":
				live.Session = "other"
			case "actor":
				live.Actor = "other"
			case "instance":
				live.Instance = "other"
				cfg.Grants[live] = cfg.Grants[s]
			case "generation":
				cfg.Generation = 0
			case "tool":
				delete(cfg.Grants, s)
			case "input":
				args = `{"text":"ok","actor":"other"}`
			}
			r, err := start(t.Context(), &reg, cfg, declared, receiptScript)
			if missing == "generation" {
				if !errors.Is(err, ErrDenied) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx := t.Context()
			if missing != "identity" {
				ctx = scopeContext(ctx, live)
			}
			if _, err := invoke(ctx, &reg, nil, args); err == nil || len(r.receipts) != 0 {
				t.Fatal("operation admitted")
			}
		})
	}
}

func TestBridgeErrorsAreClosedAndRedacted(t *testing.T) {
	for _, tc := range []struct{ wire, want string }{
		{`{"protocolVersion":2,"requestId":"test"}`, "invalid_request"},
		{`{"protocolVersion":1,"requestId":"other"}`, "invalid_request"},
		{`{"protocolVersion":1,"requestId":"test","pluginId":"example"}`, "invalid_request"},
		{`{"protocolVersion":1,"requestId":"test","method":"demo.echo","payload":"ok"}`, "runtime_failed"},
	} {
		src := fmt.Sprintf(`(async (wire,send)=>{const r=JSON.parse(send('%s'));return JSON.stringify({protocolVersion:1,requestId:'test',ok:true,data:JSON.stringify(r.error)})})`, tc.wire)
		v, err := newVM(t.Context(), src)
		if err != nil {
			t.Fatal(err)
		}
		out, err := v.call(t.Context(), request{1, "test", "invoke", ""}, func(context.Context, request) (string, error) { return "", errors.New("internal detail") })
		var f fault
		if err != nil || !decode(out, &f) || f.Code != tc.want || f.Retryable || (f.Message != "Runtime failed" && f.Message != "Invalid request") {
			t.Fatalf("fault=%s err=%v", out, err)
		}
	}
}
