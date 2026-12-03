package subagent

import (
	"context"
	"encoding/json"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// Deprecated: this is the legacy single-call prompt, not the Coder definition.
const CoderPrompt = "你是编程助手。"

// Deprecated: retained for source compatibility with the legacy message API.
type MessageType = int

const (
	MsgPrompt MessageType = iota
	MsgFinish
)

// Deprecated: retained for source compatibility with the legacy message API.
type Message struct {
	Sender    string
	Receiver  string
	Payload   string
	SessionID string
}

// CallCoder sends one text-only request to the supplied provider.
// Deprecated: the runtime uses the managed subagent runner instead. This
// compatibility entry point does not register tools or start a managed run.
func CallCoder(ctx context.Context, provider core.LLMProvider, route core.RouteContext, contentBlocks string) (string, error) {
	responseMsg, err := provider.Chat(ctx, core.ChatRequest{
		Messages: []core.ChatMessage{
			{Role: core.RoleSystem, Content: CoderPrompt},
			{Role: core.RoleUser, Content: contentBlocks},
		},
		Route: route,
	})
	if err != nil {
		runtimescope.FromContext(ctx).Log().Error(logs.SYSTEM, err.Error())
		return "", err
	}
	if content, ok := responseMsg.Message.Content.(string); ok {
		return content, nil
	}
	bytes, _ := json.Marshal(responseMsg.Message.Content)
	return string(bytes), nil
}
