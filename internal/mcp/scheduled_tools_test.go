package mcp

import (
	"strings"
	"testing"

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
}
