//go:build plugins

package instance

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

// Two legacy echo artifacts keep their independent plugin__<id>__ names,
// grants and lifecycle switches while sharing the model tool namespace.
func TestPluginLegacyEchoArtifactsCoexist(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "legacy-compat").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	admins := map[string]pluginAdmin{}
	for _, plugin := range []string{plugins.Bundled, plugins.Local} {
		a := pluginAdmin{t, m, id, plugin}
		install := map[string]any{"action": "install"}
		if plugin == plugins.Local {
			install["artifact"] = localArtifact(t, "local")
		}
		a.do(install, 200)
		a.grant(plugins.Echo)
		if status := a.action("enable"); !status.Active || !status.Enabled {
			t.Fatalf("%s did not activate: %+v", plugin, status)
		}
		admins[plugin] = a
	}
	const bundledName, localName = "plugin__builtin__echo", "plugin__localdemo__echo"
	checkBoth := func(t *testing.T) {
		t.Helper()
		e := m.instances[id].runtime.Engine
		e.Models = nil
		rounds := 0
		e.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
			rounds = n
			switch n {
			case 1:
				for _, name := range []string{bundledName, localName} {
					count := 0
					for _, tool := range req.Tools {
						if tool.Name == name {
							count++
						}
					}
					if count != 1 {
						return nil, fmt.Errorf("%s visible %d times", name, count)
					}
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{
					{ID: "bundled-call", Type: "function", Function: core.ToolCallFunction{Name: bundledName, Arguments: `{"text":"fixture-echo"}`}},
					{ID: "local-call", Type: "function", Function: core.ToolCallFunction{Name: localName, Arguments: `{"text":"fixture-echo"}`}},
				}}}, nil
			case 2:
				for _, check := range []struct{ id, want string }{{"bundled-call", "fixture-echo"}, {"local-call", "fixture-echo"}} {
					found := slices.ContainsFunc(req.Messages, func(message core.ChatMessage) bool {
						return message.Role == core.RoleTool && message.ToolCallID == check.id && strings.Contains(fmt.Sprint(message.Content), check.want)
					})
					if !found {
						return nil, fmt.Errorf("missing %s result", check.id)
					}
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
			default:
				return nil, fmt.Errorf("unexpected round %d", n)
			}
		}}
		result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, llm.RunContext{
			ActorPlatform: "fixture", ActorUserID: "synthetic-actor", InstanceID: id, SessionID: "allowed",
		})
		if result.Error != nil || result.Content != "done" || rounds != 2 {
			t.Fatalf("coexistence dialogue: %+v rounds=%d", result, rounds)
		}
	}
	checkBoth(t)

	// A live tool switch revokes the displayed call without disabling either VM.
	cfg := m.instances[id].runtime.Scope.Config
	admins[plugins.Local].checkDialogue("allowed", "stale", func() {
		if err := cfg.Update(llm.DisabledToolsKey, `["plugin__localdemo__echo"]`, false); err != nil {
			t.Error(err)
		}
	})
	admins[plugins.Local].checkDialogue("allowed", "", nil)
	admins[plugins.Bundled].checkDialogue("allowed", "fixture-echo", nil)
	if err := cfg.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	checkBoth(t)

	// Disabling one legacy artifact removes only its own tool.
	admins[plugins.Local].action("disable")
	admins[plugins.Local].checkDialogue("allowed", "", nil)
	admins[plugins.Bundled].checkDialogue("allowed", "fixture-echo", nil)

	if status := admins[plugins.Local].action("enable"); !status.Active || !status.Enabled {
		t.Fatalf("local re-enable: %+v", status)
	}
	checkBoth(t)

	admins[plugins.Bundled].action("disable")
	admins[plugins.Bundled].checkDialogue("allowed", "", nil)
	admins[plugins.Local].checkDialogue("allowed", "fixture-echo", nil)
}
