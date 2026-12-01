package onebot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/model"
)

func TestOneBotHistoryForwardText(t *testing.T) {
	raw := json.RawMessage(`[{"type":"node","data":{"content":[{"type":"text","data":{"text":"generated original"}},{"type":"image","data":{"url":"https://media.invalid/private"}}]}},{"type":"node","data":{"id":"fixture-reference"}}]`)
	text := historyForwardText(raw)
	if !strings.Contains(text, "generated original[image]") || !strings.Contains(text, "fixture-reference") || strings.Contains(text, "media.invalid") {
		t.Fatalf("forward original: %q", text)
	}
}

func TestHistoryMessageTextExpandsInlineForwardOnly(t *testing.T) {
	inline := json.RawMessage(`[{"type":"forward","data":{"id":"fwd-1","content":[` +
		`{"type":"node","data":{"nickname":"Alice","content":[{"type":"text","data":{"text":"hello"}},{"type":"image","data":{"file":"x"}}]}}]}}]`)
	if got, _ := historyMessageText(inline); got != "[forward]\nAlice: hello[image]" {
		t.Fatalf("inline forward = %q", got)
	}
	idOnly := json.RawMessage(`[{"type":"forward","data":{"id":"fwd-1"}}]`)
	if got, _ := historyMessageText(idOnly); got != "[forward]" {
		t.Fatalf("id-only forward = %q, want placeholder without a platform call", got)
	}
	huge := strings.Repeat("x", maxHistoryForwardText)
	bounded := json.RawMessage(`[{"type":"forward","data":{"content":[{"type":"node","data":{"nickname":"A","content":"` + huge + `"}}]}}]`)
	if got, _ := historyMessageText(bounded); len(got) > maxHistoryForwardText {
		t.Fatalf("forward expansion not bounded: %d bytes", len(got))
	}
}

func TestOneBotHistoryAttachesImageDescriptionAfterVision(t *testing.T) {
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, map[string]string{chathistory.GroupWhitelistKey: "42"})
	db := enableHistoryTest(t, engine)
	c := &wsConnection{engine: engine}
	event := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: 42, UserID: 43, MessageID: 9,
		Message: json.RawMessage(`[{"type":"image","data":{"file":"x"}}]`)}
	c.recordIncomingHistory(event, "")
	c.recordIncomingHistory(event, "fixture description")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var content, description string
	var rows int
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*), MAX(content), MAX(image_description) FROM chat_history`).Scan(&rows, &content, &description); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || content != "[image]" || description != "fixture description" {
		t.Fatalf("rows=%d content=%q description=%q", rows, content, description)
	}
}
