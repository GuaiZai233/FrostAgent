package toolruntime

import (
	"context"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestPluginCallRequiresLiveExactExecutor(t *testing.T) {
	var a, b Registry
	var current, other Handle
	var retained context.Context
	reg := fixture("plugin__host__read")
	reg.Owner.Source = Plugin
	reg.Tool.Execute = func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
		retained = ctx
		if current.CheckPluginCall(ctx) != nil || other.CheckPluginCall(ctx) == nil {
			t.Fatal("wrong registry authority")
		}
		return core.ToolExecutionResult{}, nil
	}
	current = mustRegister(t, &a, reg)
	other = mustRegister(t, &b, reg)
	ctx, s := a.Snapshot(t.Context(), nil)
	if current.CheckPluginCall(ctx) == nil {
		t.Fatal("snapshot is not a running call")
	}
	if _, err := bind(t, s, reg.Tool.Definition.Name).Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if retained == nil || current.CheckPluginCall(retained) == nil {
		t.Fatal("executor authority survived return")
	}
}
