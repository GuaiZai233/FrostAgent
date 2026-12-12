package toolruntime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func fixture(name string) Registration {
	return Registration{
		Owner: Owner{Builtin, "host", 1},
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Parameters: map[string]any{"type": "object"}},
			Execute: func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{Content: name}, nil
			},
		},
		Check: func(context.Context) error { return nil },
	}
}

func TestRegisterValidatesOriginAndDefinition(t *testing.T) {
	for _, tc := range []struct {
		source      Source
		owner, name string
		valid       bool
	}{
		{Builtin, "host", "memory", true}, {Builtin, "host", "mcp__x__y", false}, {Builtin, "host", "plugin__x__y", false},
		{MCP, "srv-name", "mcp__srv_name__read_abcd1234", true}, {MCP, "srv", "memory", false}, {MCP, "srv", "mcp__broken", false},
		{Plugin, "a", "plugin__a__read", true}, {Plugin, "a", "plugin__b__read", false}, {Plugin, "a", "send_message", false},
		{Plugin, "a__b", "plugin__a__b__read", false}, {Plugin, "a", "mcp__a__read", false},
		{Builtin, "", "read", false}, {"other", "host", "read", false}, {Builtin, "host", "bad/name", false}, {Builtin, "host", strings.Repeat("n", 65), false},
	} {
		reg := fixture(tc.name)
		reg.Owner = Owner{tc.source, tc.owner, 1}
		_, err := new(Registry).Register(reg)
		if (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	for name, mutate := range map[string]func(*Registration){
		"generation":  func(r *Registration) { r.Owner.Generation = 0 },
		"executor":    func(r *Registration) { r.Tool.Execute = nil },
		"check":       func(r *Registration) { r.Check = nil },
		"description": func(r *Registration) { r.Tool.Definition.Description = strings.Repeat("a", 65537) },
		"size":        func(r *Registration) { r.Tool.Definition.Parameters["description"] = strings.Repeat("a", 256<<10) },
		"type":        func(r *Registration) { r.Tool.Definition.Parameters["type"] = "array" },
		"property": func(r *Registration) {
			r.Tool.Definition.Parameters["properties"] = map[string]any{"a": map[string]any{"type": "typo"}}
		},
		"required": func(r *Registration) { r.Tool.Definition.Parameters["required"] = 1 },
		"ref":      func(r *Registration) { r.Tool.Definition.Parameters["$ref"] = "https://invalid.example/schema" },
		"cycle":    func(r *Registration) { r.Tool.Definition.Parameters["self"] = r.Tool.Definition.Parameters },
	} {
		t.Run(name, func(t *testing.T) {
			reg := fixture("read")
			mutate(&reg)
			if _, err := new(Registry).Register(reg); !errors.Is(err, ErrInvalid) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestHandleDisposesOnlyItsOwnRegistration(t *testing.T) {
	var a, b Registry
	reg := fixture("read")
	first, err := a.Register(reg)
	if err != nil {
		t.Fatal(err)
	}
	other, err := b.Register(reg)
	if err != nil {
		t.Fatal(err)
	}
	reg.Owner.Generation++
	if _, err := a.Register(reg); !errors.Is(err, ErrConflict) || a.entries["read"].owner.Generation != 1 {
		t.Fatal("conflict replaced original registration")
	}
	first.Dispose()
	next, err := a.Register(reg)
	if err != nil || first.ID() == next.ID() {
		t.Fatalf("replacement: %v", err)
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(first.Dispose)
	}
	wg.Wait()
	if a.entries["read"].id != next.ID() || b.entries["read"].id != other.ID() {
		t.Fatal("stale handle affected replacement or another registry")
	}
	next.Dispose()
	other.Dispose()
	Handle{}.Dispose()
	if len(a.entries)+len(b.entries) != 0 {
		t.Fatal("registrations leaked")
	}
}

func TestPublishMCPKeepsExactOwnershipAndLiveChecks(t *testing.T) {
	var r, other Registry
	const name = "mcp__fixture__read"
	reg := fixture(name)
	reg.Owner = Owner{MCP, "fixture", 1}
	reg.Check = func(context.Context) error { return ErrUnavailable }
	first := r.PublishMCP(nil, []Registration{reg})[name]
	foreign := other.PublishMCP(nil, []Registration{reg})[name]
	builtin, err := r.Register(fixture("native"))
	if err != nil {
		t.Fatal(err)
	}
	bad := fixture("mcp__fixture__bad")
	bad.Owner = reg.Owner
	bad.Check = nil
	if published := r.PublishMCP([]Handle{foreign, builtin}, []Registration{reg, bad, fixture("another")}); len(published) != 0 {
		t.Fatalf("replaced or admitted invalid registrations: %v", published)
	}
	ctx, view := r.Snapshot(t.Context(), nil)
	if first.ID() == 0 || len(view.Tools()) != 2 || !view.Has("native") || !view.Has(name) || view.Available(ctx, name) {
		t.Fatalf("discovery or live check: %v", view.Tools())
	}
	call := core.ToolCall{Function: core.ToolCallFunction{Name: name}}
	i, _ := view.Bind(call)
	if _, err := i.Execute(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("dispatch: %v", err)
	}
	reg.Check = func(context.Context) error { return nil }
	next := r.PublishMCP([]Handle{first}, []Registration{reg})[name]
	r.PublishMCP([]Handle{first}, nil)
	ctx, view = r.Snapshot(t.Context(), nil)
	if next.ID() == first.ID() || !view.Available(ctx, name) {
		t.Fatal("stale handle removed replacement")
	}
}
