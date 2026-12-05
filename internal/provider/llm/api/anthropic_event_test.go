package api

import (
	"encoding/json"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestAnthropicCompletionWithNoEnabledTools(t *testing.T) {
	const id = "sat_fixture"
	const result = `{"event":"subagent_completed","result":{"report":"verified"}}`
	call := core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: "use_subagent", Arguments: `{"tasks":[{"agent":"Coder","task":"check"}]}`}}
	req := core.ChatRequest{Model: "fixture", Messages: []core.ChatMessage{
		{Role: core.RoleUser, Content: "check"},
		{Role: core.RoleAssistant, SyntheticToolCall: true, ToolCalls: []core.ToolCall{call}},
		{Role: core.RoleTool, ToolCallID: id, Content: result},
	}}
	payload, err := anthropicRequest(req, stateOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Tools    []struct{ Name string }
		Choice   struct{ Type string } `json:"tool_choice"`
		Messages []struct {
			Role    string
			Content []struct {
				Type, ID, Name string
				ToolUseID      string `json:"tool_use_id"`
				Content        []struct{ Text string }
			}
		}
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Choice.Type != "none" || len(wire.Tools) != 1 || wire.Tools[0].Name != call.Function.Name || len(wire.Messages) != 3 {
		t.Fatalf("expected historical declaration with all tools disabled: %s", raw)
	}
	assistant, user := wire.Messages[1], wire.Messages[2]
	if assistant.Role != "assistant" || len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" || assistant.Content[0].ID != id ||
		user.Role != "user" || len(user.Content) != 1 || user.Content[0].Type != "tool_result" || user.Content[0].ToolUseID != id ||
		len(user.Content[0].Content) != 1 || user.Content[0].Content[0].Text != result {
		t.Fatalf("unpaired or relabeled tool data: %s", raw)
	}
}
