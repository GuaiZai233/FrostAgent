package botstatus

import (
	"context"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestSetToolEnabledManagesRegisteredExtension(t *testing.T) {
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "extension.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	defer scope.Cancel()
	const instance = "fixture-instance"
	scope.SetInstanceID(instance)
	engine := &llm.Engine{Scope: scope, InstanceID: instance}
	if err := engine.InstallTools(nil, nil); err != nil {
		t.Fatal(err)
	}
	group, err := engine.ExtensionHost().Prepare(toolruntime.ExtensionOwner{Instance: instance, ID: "ext", Generation: 1}, toolruntime.ExtensionRegistration{
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: "ext_toggle", Description: "Extension toggle", Parameters: map[string]any{"type": "object"}},
			Execute: func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{Content: "ok"}, nil
			},
		},
		Check: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	handle := group.Handle("ext_toggle")
	if err := group.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	service := New(engine, "test", "")
	service.engine.SessionManager = nil
	request := func(enabled bool) *connect.Request[v1.SetToolEnabledRequest] {
		return connect.NewRequest(&v1.SetToolEnabledRequest{Name: "ext_toggle", Enabled: enabled})
	}
	if _, err := service.SetToolEnabled(t.Context(), request(false)); err != nil {
		t.Fatalf("disable extension: %v", err)
	}
	if engine.ToolEnabled("ext_toggle") {
		t.Fatal("extension switch did not persist")
	}
	overview, err := service.GetOverview(context.Background(), connect.NewRequest(&v1.GetOverviewRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range overview.Msg.Tools {
		if tool.Name == "ext_toggle" {
			found = true
			if tool.Enabled || !tool.Available || tool.Description != "Extension toggle" {
				t.Fatalf("extension card: %+v", tool)
			}
		}
	}
	if !found {
		t.Fatal("registered extension missing from overview")
	}
	if _, err := service.SetToolEnabled(t.Context(), request(true)); err != nil || !engine.ToolEnabled("ext_toggle") {
		t.Fatalf("enable extension: %v", err)
	}
	handle.Dispose()
	if _, err := service.SetToolEnabled(t.Context(), request(false)); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("disposed extension still manageable: %v", err)
	}
}
