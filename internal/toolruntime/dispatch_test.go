package toolruntime

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func mustRegister(t *testing.T, r *Registry, reg Registration) Handle {
	t.Helper()
	h, err := r.Register(reg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func bind(t *testing.T, s *Snapshot, name string) *Invocation {
	t.Helper()
	i, ok := s.Bind(core.ToolCall{ID: "same", Function: core.ToolCallFunction{Name: name, Arguments: `{}`}})
	if !ok {
		t.Fatalf("not advertised: %s", name)
	}
	return i
}

func TestSnapshotBindsOriginalRequestPolicy(t *testing.T) {
	type key struct{}
	var captures, executions int
	r := NewRegistryWithRequestPolicy(func(ctx context.Context) Policy {
		captures++
		id, ok := ctx.Value(key{}).(int)
		if !ok {
			return nil
		}
		return func(current context.Context, _ string) bool { return current.Value(key{}) == id }
	})
	reg := fixture("read")
	reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		executions++
		return core.ToolExecutionResult{Content: "ok"}, nil
	}
	mustRegister(t, r, reg)
	if _, s := r.Snapshot(t.Context(), func(context.Context, string) bool { return true }); s.Has("read") {
		t.Fatal("missing request policy granted access")
	}
	base := context.WithValue(t.Context(), key{}, 1)
	allowed := true
	ctx, view := r.Snapshot(base, func(context.Context, string) bool { return allowed })
	changed := context.WithValue(ctx, key{}, 2)
	if view.Available(changed, "read") || !view.Available(ctx, "read") {
		t.Fatal("request binding lost")
	}
	if _, err := bind(t, view, "read").Execute(changed); !errors.Is(err, ErrUnavailable) {
		t.Fatal("caller policy replaced the captured request")
	}
	allowed = false
	if _, err := bind(t, view, "read").Execute(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatal("captured request bypassed caller restriction")
	}
	fresh, next := r.Snapshot(changed, nil)
	if _, err := bind(t, next, "read").Execute(fresh); err != nil || executions != 1 || captures != 3 {
		t.Fatalf("fresh call: %v executions=%d captures=%d", err, executions, captures)
	}
}

func TestSnapshotDropsResultAfterRequestRevocation(t *testing.T) {
	live := true
	r := NewRegistryWithRequestPolicy(func(context.Context) Policy {
		return func(context.Context, string) bool { return live }
	})
	reg := fixture("read")
	reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		live = false
		return core.ToolExecutionResult{Content: "late"}, nil
	}
	mustRegister(t, r, reg)
	ctx, view := r.Snapshot(t.Context(), nil)
	if out, err := bind(t, view, "read").Execute(ctx); !errors.Is(err, ErrUnavailable) || out.Content != "" {
		t.Fatalf("delivered after request revocation: %+v %v", out, err)
	}
}

func TestSnapshotOwnsSchemaAndRegistration(t *testing.T) {
	var r Registry
	reg := fixture("read")
	values := []int64{9007199254740993}
	reg.Tool.Definition.Parameters["properties"] = map[string]any{"id": map[string]any{"enum": values}}
	first := mustRegister(t, &r, reg)
	values[0] = 2
	ctx, s := r.Snapshot(t.Context(), nil)
	items := func() []any {
		return s.Tools()[0].Parameters["properties"].(map[string]any)["id"].(map[string]any)["enum"].([]any)
	}
	items()[0] = 3
	if items()[0] != json.Number("9007199254740993") {
		t.Fatal("mutable or lossy schema")
	}
	first.Dispose()
	reg.Owner.Generation++
	reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		t.Fatal("wrong generation")
		return core.ToolExecutionResult{}, nil
	}
	mustRegister(t, &r, reg)
	if _, err := bind(t, s, "read").Execute(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale execution: %v", err)
	}
	if _, ok := s.Bind(core.ToolCall{}); ok {
		t.Fatal("unadvertised call accepted")
	}
}

func TestDispatchRechecksAuthorityAndDelivery(t *testing.T) {
	for _, stage := range []string{"execute", "commit"} {
		for _, change := range []string{"revoke", "permission", "policy", "cancel", "other request"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				var r Registry
				reg := fixture("send_message")
				active, allowed, count := true, true, 0
				reg.Check = func(context.Context) error {
					if !active {
						return ErrUnavailable
					}
					return nil
				}
				reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
					count++
					return core.ToolExecutionResult{MessagePayload: "prepared"}, nil
				}
				h := mustRegister(t, &r, reg)
				base, cancel := context.WithCancel(t.Context())
				defer cancel()
				policy := func(context.Context, string) bool { return allowed }
				ctx, s := r.Snapshot(base, policy)
				i := bind(t, s, "send_message")
				if stage == "commit" {
					if _, err := i.Execute(ctx); err != nil {
						t.Fatal(err)
					}
				}
				switch change {
				case "revoke":
					h.Dispose()
				case "permission":
					active = false
				case "policy":
					allowed = false
				case "cancel":
					cancel()
				case "other request":
					ctx, _ = r.Snapshot(base, policy)
				}
				if stage == "execute" {
					if _, err := i.Execute(ctx); err == nil || count != 0 {
						t.Fatal("executed without authority")
					}
				}
				if i.AdmitDelivery(ctx) == nil {
					t.Fatal("invalid delivery admitted")
				}
				_, fresh := r.Snapshot(base, policy)
				if change != "other request" && fresh.Has("send_message") {
					t.Fatal("new request retained disabled tool")
				}
			})
		}
	}
}

func TestSingleUseAndExternalResults(t *testing.T) {
	for _, source := range []Source{Builtin, MCP, Plugin} {
		var r Registry
		name := "send_message"
		if source != Builtin {
			name = string(source) + "__host__read"
		}
		reg := fixture(name)
		reg.Owner.Source = source
		out := core.ToolExecutionResult{Content: `{"messages":[{}]}`, RawResult: "original", HistoryRestricted: true, MemoryWritten: true, MessagePayload: "message", PlatformActionPayload: "action", HistoryRefID: "foreign"}
		reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) { return out, nil }
		mustRegister(t, &r, reg)
		ctx, s := r.Snapshot(t.Context(), nil)
		i := bind(t, s, name)
		got, err := i.Execute(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if source == Builtin {
			if got != out || i.AdmitDelivery(ctx) != nil {
				t.Fatal("lost native result")
			}
		} else if got != (core.ToolExecutionResult{Content: out.Content, RawResult: out.RawResult, HistoryRestricted: true}) {
			t.Fatalf("external authority leaked: %+v", got)
		}
		if _, err := i.Execute(ctx); err == nil || i.AdmitDelivery(ctx) == nil {
			t.Fatal("replay admitted")
		}
	}
}

func TestBuiltinDiagnosticRequiresCurrentNativeBinding(t *testing.T) {
	for _, source := range []Source{Builtin, MCP, Plugin} {
		var r Registry
		name := "native"
		if source != Builtin {
			name = string(source) + "__host__read"
		}
		reg := fixture(name)
		reg.Owner.Source = source
		var reason error
		reg.Check = func(context.Context) error { return reason }
		reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			t.Fatal("diagnosis executed the tool")
			return core.ToolExecutionResult{}, nil
		}
		h := mustRegister(t, &r, reg)
		ctx, view := r.Snapshot(t.Context(), nil)
		reason = BuiltinDiagnostic("configure endpoint")
		_, hidden := r.Snapshot(t.Context(), nil)
		if hidden.Has(name) || hidden.Rejection(name) != nil || view.Available(ctx, name) {
			t.Fatal("diagnostic granted visibility or execution")
		}
		i := bind(t, view, name)
		got, err := i.Execute(ctx)
		if source == Builtin {
			if err != nil || got != (core.ToolExecutionResult{Content: reason.Error()}) || i.AdmitDelivery(ctx) == nil {
				t.Fatalf("native diagnostic: %+v, %v", got, err)
			}
		} else if !errors.Is(err, ErrUnavailable) || got.Content != "" {
			t.Fatalf("external diagnostic accepted: %+v, %v", got, err)
		}
		h.Dispose()
		if got, err := bind(t, view, name).Execute(ctx); !errors.Is(err, ErrUnavailable) || got.Content != "" {
			t.Fatalf("revoked diagnostic: %+v, %v", got, err)
		}
	}
}

func TestConcurrentRegistryViews(t *testing.T) {
	var r Registry
	var calls atomic.Int32
	reg := fixture("sample")
	reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		calls.Add(1)
		return core.ToolExecutionResult{}, nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				h, err := r.Register(reg)
				if err != nil && !errors.Is(err, ErrConflict) {
					t.Error(err)
					return
				}
				ctx, s := r.Snapshot(t.Context(), nil)
				for _, tool := range s.Tools() {
					i, ok := s.Bind(core.ToolCall{Function: core.ToolCallFunction{Name: tool.Name}})
					if !ok {
						t.Error("torn snapshot")
						return
					}
					if _, err := i.Execute(ctx); err != nil && !errors.Is(err, ErrUnavailable) {
						t.Error(err)
					}
				}
				h.Dispose()
			}
		})
	}
	wg.Wait()
	if calls.Load() == 0 || len(r.entries) != 0 {
		t.Fatal("no executions or leaked registration")
	}
}

func TestExecutionGuardRunsUnlockedAndRechecksRegistration(t *testing.T) {
	var r Registry
	reg := fixture("probe")
	reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		t.Fatal("retired executor was invoked")
		return core.ToolExecutionResult{}, nil
	}
	h := mustRegister(t, &r, reg)
	ctx, s := r.Snapshot(t.Context(), nil)
	inv := bind(t, s, "probe")
	checked := false
	_, err := inv.ExecuteGuarded(ctx, nil, func() error {
		checked = true
		// A writer must be able to retire and replace this registration while
		// a caller is checking access, even with the same name and owner.
		h.Dispose()
		mustRegister(t, &r, reg)
		return nil
	})
	if !checked || !errors.Is(err, ErrUnavailable) || !errors.Is(inv.CheckCurrent(ctx), ErrUnavailable) {
		t.Fatalf("retired registration: checked=%t err=%v", checked, err)
	}
}

func TestPairRechecksAllRegistrationsAfterPolicy(t *testing.T) {
	var r Registry
	text, sticker := fixture("text"), fixture("sticker")
	prepare := func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
		return core.ToolExecutionResult{MessagePayload: "prepared"}, nil
	}
	text.Tool.Execute, sticker.Tool.Execute = prepare, prepare
	h := mustRegister(t, &r, text)
	revoke := false
	sticker.Check = func(context.Context) error {
		if revoke {
			h.Dispose()
		}
		return nil
	}
	mustRegister(t, &r, sticker)
	ctx, s := r.Snapshot(t.Context(), nil)
	a, b := bind(t, s, "text"), bind(t, s, "sticker")
	if _, err := a.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(ctx); err != nil {
		t.Fatal(err)
	}
	revoke = true
	if err := a.AdmitDelivery(ctx, b); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale pair: %v", err)
	}
}
