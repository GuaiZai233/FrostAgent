package mcp

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestScheduledToolCatalogAndRevocation(t *testing.T) {
	server := NewServerRuntime(ServerConfig{ID: "synthetic-weather", Enabled: true})
	server.status = StatusConnected
	server.session = &officialmcp.ClientSession{}
	manager := &Manager{servers: map[string]*ServerRuntime{server.ID(): server}}
	tool := &officialmcp.Tool{Name: "forecast", Annotations: &officialmcp.ToolAnnotations{ReadOnlyHint: true}}
	server.Catalog().UpdateRemote([]*officialmcp.Tool{tool, {Name: "update"}}, nil)
	available := manager.ScheduledTools()
	if len(available) != 1 || available[0].Definition.Name != SanitizeExposedToolName(server.ID(), tool.Name) {
		t.Fatalf("scheduled tools: %+v", available)
	}
	id := available[0].ID
	tool.Annotations.ReadOnlyHint = false
	server.Catalog().UpdateRemote([]*officialmcp.Tool{tool}, nil)
	if _, err := manager.CallScheduledTool(t.Context(), id, "{}"); err == nil || !strings.Contains(err.Error(), "撤销只读能力") {
		t.Fatalf("call after revocation must fail before hitting MCP: %v", err)
	}
	if available = manager.ScheduledTools(); len(available) != 0 {
		t.Fatalf("revoked tool is still advertised: %+v", available)
	}

	server.SetToolEnabled(tool.Name, false)
	tool.Annotations.ReadOnlyHint = true
	// Simulate a catalog that still advertises the tool after the config revoke.
	server.Catalog().UpdateRemote([]*officialmcp.Tool{tool}, nil)
	if _, err := manager.CallScheduledTool(t.Context(), id, "{}"); err == nil || !strings.Contains(err.Error(), "工具已禁用") {
		t.Fatalf("call must honor revoked config even when the catalog is enabled: %v", err)
	}
}

func TestDelayedListToolsPreservesScheduledToolRevocation(t *testing.T) {
	for _, source := range []string{"startup", "explicit sync", "notification"} {
		t.Run(source, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			const toolName = "forecast"
			var calls atomic.Int32
			server := officialmcp.NewServer(&officialmcp.Implementation{Name: "weather", Version: "1.0"}, nil)
			server.AddTool(&officialmcp.Tool{
				Name:        toolName,
				InputSchema: map[string]any{"type": "object"},
				Annotations: &officialmcp.ToolAnnotations{ReadOnlyHint: true},
			}, func(context.Context, *officialmcp.CallToolRequest) (*officialmcp.CallToolResult, error) {
				calls.Add(1)
				return &officialmcp.CallToolResult{}, nil
			})

			var gateNextList atomic.Bool
			listed := make(chan struct{})
			release := make(chan struct{})
			server.AddReceivingMiddleware(func(next officialmcp.MethodHandler) officialmcp.MethodHandler {
				return func(requestCtx context.Context, method string, req officialmcp.Request) (officialmcp.Result, error) {
					if method != "tools/list" || !gateNextList.Swap(false) {
						return next(requestCtx, method, req)
					}
					result, err := next(requestCtx, method, req)
					close(listed)
					select {
					case <-release:
						return result, err
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			})

			runtime := NewServerRuntimeWithFactory(ServerConfig{ID: "synthetic-weather", Enabled: true}, func(TransportConfig) (officialmcp.Transport, error) {
				serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
				if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
					return nil, err
				}
				return clientTransport, nil
			})
			t.Cleanup(func() { _ = runtime.Stop() })
			manager := &Manager{servers: map[string]*ServerRuntime{runtime.ID(): runtime}}
			id := scheduledToolID(runtime.ID(), toolName)

			refresh := runtime.Start
			if source != "startup" {
				if err := runtime.Start(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := manager.CallScheduledTool(ctx, id, "{}"); err != nil {
					t.Fatalf("scheduled call before revocation: %v", err)
				}
				refresh = runtime.SyncCatalog
				if source == "notification" {
					runtime.mu.RLock()
					generation, session := runtime.generation, runtime.session
					runtime.mu.RUnlock()
					refresh = func(ctx context.Context) error {
						return runtime.syncCatalogForNotification(ctx, generation, session)
					}
				}
			}
			callsBeforeRevoke := calls.Load()
			gateNextList.Store(true)
			done := make(chan error, 1)
			go func() { done <- refresh(ctx) }()
			select {
			case <-listed:
			case <-ctx.Done():
				t.Fatal("ListTools did not reach the response gate")
			}

			runtime.SetToolEnabled(toolName, false)
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("catalog refresh failed: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("catalog refresh did not finish")
			}

			if _, err := manager.CallScheduledTool(ctx, id, "{}"); err == nil || !strings.Contains(err.Error(), "工具已禁用") {
				t.Errorf("scheduled call after revocation must return a disabled tool error, got %v", err)
			}
			if got := calls.Load(); got != callsBeforeRevoke {
				t.Errorf("revoked tool reached the connector: calls before=%d after=%d", callsBeforeRevoke, got)
			}
			if item, ok := runtime.Catalog().Get(toolName); !ok || item.Enabled || !item.ReadOnly {
				t.Errorf("catalog must retain the tool with its revoked policy: %+v, found=%t", item, ok)
			}
			if available := manager.ScheduledTools(); len(available) != 0 {
				t.Errorf("revoked tool is still advertised: %+v", available)
			}
		})
	}
}
