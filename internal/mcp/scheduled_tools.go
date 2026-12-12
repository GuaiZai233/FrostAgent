package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// ScheduledTool is an MCP tool with a read-only hint. The hint is not a sandbox:
// administrators must trust the connector and opt in to each tool for each task.
type ScheduledTool struct {
	ID         string
	Label      string
	Definition core.Tool
}

func scheduledToolID(serverID, remoteName string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(serverID)) + "." + encode([]byte(remoteName))
}

func (m *Manager) ScheduledTools() []ScheduledTool {
	if m == nil {
		return nil
	}
	var result []ScheduledTool
	for _, srv := range m.ListServers() {
		if !srv.IsAvailable() {
			continue
		}
		serverID := srv.ID()
		for _, item := range srv.Catalog().EffectiveItems() {
			if item.ReadOnly {
				result = append(result, ScheduledTool{
					ID: scheduledToolID(serverID, item.RemoteName), Label: serverID + ": " + item.RemoteName,
					Definition: core.Tool{Name: SanitizeExposedToolName(serverID, item.RemoteName), Description: item.Description, Parameters: item.Parameters},
				})
			}
		}
	}
	slices.SortFunc(result, func(a, b ScheduledTool) int { return strings.Compare(a.Label, b.Label) })
	return result
}

func (m *Manager) CallScheduledTool(ctx context.Context, id, args string) (string, error) {
	server, name, ok := strings.Cut(id, ".")
	if !ok {
		return "", errors.New("无效的定时任务工具标识")
	}
	serverID, serverErr := base64.RawURLEncoding.Strict().DecodeString(server)
	remoteName, nameErr := base64.RawURLEncoding.Strict().DecodeString(name)
	if serverErr != nil || nameErr != nil || len(serverID) == 0 || len(remoteName) == 0 {
		return "", errors.New("无效的定时任务工具标识")
	}
	srv, ok := m.GetServer(string(serverID))
	if !ok {
		return "", errors.New("定时任务的 MCP 服务已移除")
	}
	return srv.callTool(ctx, string(remoteName), args, true)
}
