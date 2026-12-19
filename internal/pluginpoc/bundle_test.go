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
	if _, err := call.Execute(old); !errors.Is(err, toolruntime.ErrUnavailable) || second.session.next != 0 {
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
	for _, step := range []struct {
		method, want string
		calls        int
	}{{"start", "echo", 0}, {"invoke", "from-host", 1}, {"stop", "disposed", 0}} {
		calls := 0
		got, err := v.call(t.Context(), request{1, "test", step.method, "from-tool"}, func(_ context.Context, r request) (string, error) {
			calls++
			if r.Method != "demo.echo" || r.Payload != "from-tool" {
				t.Fatal("unexpected request")
			}
			return "from-host", nil
		})
		if err != nil || got != step.want || calls != step.calls {
			t.Fatalf("%s: %q %v calls=%d", step.method, got, err, calls)
		}
	}
}
