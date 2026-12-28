//go:build plugins

package modelts

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestGuestRequestDoesNotCopyProviderState(t *testing.T) {
	state := &core.ProviderState{Format: "private-format", Model: "private-model", Content: json.RawMessage(`"private-reasoning"`)}
	input := core.ChatRequest{
		Model: "private-model", TraceID: "private-trace", UsageModule: "private-module",
		Messages: []core.ChatMessage{{Role: core.RoleAssistant, Content: "visible", ProviderState: state}},
	}
	wire, err := json.Marshal(guestRequest(input))
	if err != nil || strings.Contains(string(wire), "private-") || !strings.Contains(string(wire), "visible") {
		t.Fatalf("guest request lost public content or copied private data: %v", err)
	}
	response := &core.ChatResponse{Message: input.Messages[0]}
	if publicResponse(response).Message.ProviderState != nil || response.Message.ProviderState != state || input.Messages[0].ProviderState != state {
		t.Fatal("provider continuation crossed the bridge or mutation escaped to the original request")
	}
}
