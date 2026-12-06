package api

import (
	"encoding/json"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestGeminiDistinguishesSyntheticCompletionFromProviderCalls(t *testing.T) {
	for _, synthetic := range []bool{false, true} {
		fn := core.ToolCallFunction{Name: "use_subagent", Arguments: `{}`}
		req := core.ChatRequest{Model: "fixture", Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "test"},
			{Role: core.RoleAssistant, SyntheticToolCall: synthetic, ToolCalls: []core.ToolCall{{ID: "sat_fixture", Type: "function", Function: fn}}},
			{Role: core.RoleTool, ToolCallID: "sat_fixture", Content: `{"event":"subagent_completed"}`},
		}}
		payload, err := geminiRequest(req, stateOrigin{})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Contents []struct {
				Parts []struct {
					Signature []byte               `json:"thoughtSignature"`
					Call      *struct{ ID string } `json:"functionCall"`
					Response  *struct{ ID string } `json:"functionResponse"`
				}
			}
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		var signature, callID, responseID string
		for _, content := range wire.Contents {
			for _, part := range content.Parts {
				if part.Call != nil {
					signature, callID = string(part.Signature), part.Call.ID
				}
				if part.Response != nil {
					responseID = part.Response.ID
				}
			}
		}
		want := ""
		if synthetic {
			want = "skip_thought_signature_validator"
		}
		if signature != want || callID != "sat_fixture" || callID != responseID {
			t.Errorf("synthetic=%t signature=%q call=%q response=%q", synthetic, signature, callID, responseID)
		}
	}
}
