//go:build pluginpoc

package pluginpoc

import (
	"context"
	"errors"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestCordisOldSnapshotCannotReachReplacement(t *testing.T) {
	var reg toolruntime.Registry
	s := Scope{"instance", "actor", "session", 1}
	ctx := scopeContext(t.Context(), s)
	cfg := config(s)
	first, err := Start(ctx, &reg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	old, snapshot := reg.Snapshot(ctx, nil)
	call, ok := snapshot.Bind(core.ToolCall{Function: core.ToolCallFunction{Name: ToolName, Arguments: `{"text":"old"}`}})
	if !ok {
		t.Fatal("missing tool")
	}
	cfg.Generation++
	if _, err := Start(ctx, &reg, cfg); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Start(ctx, &reg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := call.Execute(old); !errors.Is(err, toolruntime.ErrUnavailable) || second.next != 0 {
		t.Fatalf("stale call: %v", err)
	}
	if data, err := invoke(ctx, &reg, nil, `{"text":"fresh"}`); err != nil || data != "fresh" {
		t.Fatalf("new generation: %q %v", data, err)
	}
}

func TestCordisLifecycle(t *testing.T) {
	v, err := newVM(t.Context(), example())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ method, want string }{{"start", "echo"}, {"invoke", "ok"}, {"stop", "disposed"}} {
		got, err := v.call(t.Context(), request{1, "test", step.method, "ok"}, func(_ context.Context, r request) (string, error) {
			if r.Method != "demo.echo" || r.Payload != "ok" {
				t.Fatal("unexpected request")
			}
			return r.Payload, nil
		})
		if err != nil || got != step.want {
			t.Fatalf("%s: %q %v", step.method, got, err)
		}
	}
}
