//go:build plugins

package onebot

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func TestOneBotRetiredGoStickerWaitingForSocket(t *testing.T) {
	store, err := sticker.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a native fixture")
	id := sticker.HashBytes(data)
	if err := store.Add(id, id+".gif", data); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(id, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	provider := &mockLLMProvider{responses: []*core.ChatResponse{
		{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "native", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: `{"id":"` + id + `"}`}}}}},
		{Message: core.ChatMessage{Role: core.RoleAssistant}},
	}}
	e := newTestEngine(provider)
	e.Scope = newTestScopeWithEnv(t, map[string]string{"STICKER_ACTIVITY": "1", "ENABLE_THINKING_STATUS": "false"})
	defer e.Scope.Cancel()
	if err := e.InstallTools([]llm.ToolExecutor{tools.SendStickerTool(store)}, nil); err != nil {
		t.Fatal(err)
	}
	actions := make(chan string, 4)
	c := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
		actions <- action.Action
		return qqOK(31)
	})
	c.Scope, c.engine = e.Scope, e
	event := model.OneBotEvent{PostType: "message", MessageType: "private", UserID: 12, SelfID: 11, MessageID: 21, Message: json.RawMessage(`"fixture"`)}
	turn := e.SessionManager.GetOrCreate(c.historyKey(event)).ReserveSequenceTurn(oneBotSenderLane(event.UserID), false, false)
	c.writeMu.Lock()
	finished := make(chan struct{})
	go func() { defer close(finished); processEvent(c, event, e, turn, nil) }()
	// The action registers its ACK receiver after assembling the image but
	// before attempting to take the held socket lock. No timing assumption.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c.messageMu.Lock()
		pending := len(c.pendingMessage)
		c.messageMu.Unlock()
		if pending != 0 {
			break
		}
		if time.Now().After(deadline) {
			c.writeMu.Unlock()
			t.Fatal("no sticker queued at the socket")
		}
		time.Sleep(time.Millisecond)
	}
	e.DisableStickerProvider()
	c.writeMu.Unlock()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("retired send did not return")
	}
	select {
	case action := <-actions:
		t.Fatalf("wrote after retirement: %s", action)
	default:
	}
	if len(provider.requests) != 2 {
		t.Fatalf("model rounds=%d", len(provider.requests))
	}
	messages := provider.requests[1].Messages
	last := messages[len(messages)-1]
	if last.ToolCallID != "native" || strings.Contains(fmt.Sprint(last.Content), "消息已发送") {
		t.Fatal(last)
	}
}
