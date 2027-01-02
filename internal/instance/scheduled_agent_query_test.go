//go:build plugins

package instance

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func scheduledConnector(t *testing.T, query func(context.Context, string) string) (*mcp.Manager, mcp.ScheduledTool) {
	t.Helper()
	server := sdk.NewServer(&sdk.Implementation{Name: "fixture", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name: "forecast", Description: "weather query", InputSchema: map[string]any{"type": "object"},
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		text := query(ctx, string(req.Params.Arguments))
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil
	})
	manager := mcp.NewManagerWithFactory(mcp.NewConfigStore(filepath.Join(t.TempDir(), "servers.json")), nil, func(mcp.TransportConfig) (sdk.Transport, error) {
		s, c := sdk.NewInMemoryTransports()
		_, err := server.Connect(t.Context(), s, nil)
		return c, err
	})
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.AddServer(t.Context(), mcp.ServerConfig{ID: "weather", Name: "weather", Enabled: true, Transport: mcp.TransportConfig{Type: mcp.TransportStdio, Command: "unused"}}); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		if tools := manager.ScheduledTools(); len(tools) == 1 {
			return manager, tools[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("read-only MCP tool did not become available")
	return nil, mcp.ScheduledTool{}
}

func TestPluginScheduledPausedPreviewQuery(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(*runtimeBuild) error { return nil })
	id := create(t, m, "preview-query").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	ctx := t.Context()
	var client agentservice.Client
	if err := graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	var editDuringCall atomic.Bool
	var service *scheduledtasks.Service
	var task scheduledtasks.Task
	connector, tool := scheduledConnector(t, func(context.Context, string) string {
		hits.Add(1)
		if editDuringCall.Load() {
			edit := task
			edit.Name = "changed during query"
			if _, err := service.Update(ctx, task.ID, edit); err != nil {
				t.Error(err)
			}
		}
		return "rain"
	})
	service = newScheduledTasks(m.db, id, client.RunScheduledAgent, connector, nil, rt.Scope)
	var err error
	task, err = service.Create(ctx, scheduledtasks.Task{Name: "paused", Kind: "agent", Cron: "0 9 * * *", Timezone: "UTC", Platform: "qq", MessageType: "group", TargetID: "1234", Content: "forecast", Tools: []string{tool.ID}})
	if err != nil || task.Enabled || !errors.Is(service.CheckRevision(ctx, task), scheduledtasks.ErrConflict) {
		t.Fatalf("expected paused task: %v", err)
	}
	provider := pluginlife.Definition{ID: "query-agent", Source: pluginlife.Native, Version: "test", ProvidesServices: []string{agentservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return agentservice.Provide(run, id, rt.security, rt.Scope.Log(), func(context.Context, modelservice.Scope) (string, agentservice.ScheduledHandler, error) {
				return "", func(call context.Context, input agentservice.ScheduledTask) (agentservice.ScheduledResult, error) {
					if scheduledtasks.IsPreview(call) {
						t.Error("private preview marker leaked into provider context")
					}
					values, _, err := input.Query([]core.ToolCall{{ID: "q", Function: core.ToolCallFunction{Name: tool.Definition.Name, Arguments: "{}"}}})
					if err != nil && len(values) != 0 {
						t.Error("released result after revision change")
					}
					return agentservice.ScheduledResult{Output: strings.Join(values, "")}, err
				}, nil
			})
		}}
	if err := graph.Register(ctx, provider, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	if out, err := service.Preview(ctx, task.ID); err != nil || !strings.Contains(out.Output, "rain") || hits.Load() != 1 {
		t.Fatalf("paused preview: %+v err=%v queries=%d", out, err, hits.Load())
	}
	editDuringCall.Store(true)
	if out, err := service.Preview(ctx, task.ID); !errors.Is(err, scheduledtasks.ErrConflict) || out.Output != "" || hits.Load() != 2 {
		t.Fatalf("edited preview: %+v err=%v queries=%d", out, err, hits.Load())
	}
}
