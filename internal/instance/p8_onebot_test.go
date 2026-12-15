//go:build plugins

package instance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/gorilla/websocket"
)

// Only the model and the far side of the OneBot socket are fixtures. The
// instance, plugin artifact, registry, delivery hook and both archives are real.
func stickerSocket(t *testing.T, provider core.LLMProvider, timeout string) (pluginAdmin, *Runtime, *websocket.Conn) {
	t.Helper()
	m := testManager(t)
	id := create(t, m, "sticker-onebot").ID
	for k, v := range map[string]string{
		"ENABLE_THINKING_STATUS": "false", "ONEBOT_ACTION_TIMEOUT": timeout,
		"STICKER_ACTIVITY": "10", "STICKER_ACTIVITY_MODE": "bot_turns", "ADMIN_QQ_IDS": "12",
	} {
		if err := m.instances[id].config.Update(k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := enableStickerPlugin(t, m, id)
	r := m.instances[id].runtime
	r.Engine.ModelRouter, r.Engine.Provider, r.Engine.VisionProvider = nil, provider, nil
	server := httptest.NewServer(m)
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/instances/"+id+"/ws/onebot", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return a, r, conn
}

func stickerAction(t *testing.T, conn *websocket.Conn) model.OneBotAction {
	t.Helper()
	var action model.OneBotAction
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.ReadJSON(&action); err != nil {
		t.Fatal(err)
	}
	if action.Action != "send_private_msg" || action.Echo == "" {
		t.Fatalf("unexpected OneBot action: %+v", action)
	}
	return action
}

func stickerACK(t *testing.T, conn *websocket.Conn, action model.OneBotAction, success bool) {
	t.Helper()
	status, code := "ok", 0
	if !success {
		status, code = "failed", 100
	}
	if err := conn.WriteJSON(map[string]any{"status": status, "retcode": code, "echo": action.Echo, "data": map[string]any{"message_id": 31}}); err != nil {
		t.Fatal(err)
	}
}

func stickerOutgoing(t *testing.T, a pluginAdmin) int {
	t.Helper()
	engine := a.m.instances[a.instance].runtime.Engine
	if err := engine.ChatHistory.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := a.m.db.SQL.QueryRow(`SELECT COUNT(*) FROM chat_history WHERE instance_id=? AND role='assistant'`, a.instance).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestPluginStickerOneBotDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		pair, success, timeout, temporary bool
	}{
		{name: "single", success: true},
		{name: "pair", pair: true, success: true},
		{name: "pair refused", pair: true},
		{name: "pair timeout", pair: true, timeout: true},
		{name: "temporary", success: true, temporary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte("GIF89a synthetic-pair")
			id := sticker.HashBytes(data)
			calls := []core.ToolCall{{ID: "sticker", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: `{"id":"` + id + `"}`}}}
			if tc.pair {
				calls = append([]core.ToolCall{{ID: "text", Type: "function", Function: core.ToolCallFunction{Name: "send_message", Arguments: `{"messages":[{"type":"plain","text":"paired-text"}]}`}}}, calls...)
			}
			returned := make(chan struct{})
			provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
				message := core.ChatMessage{Role: core.RoleAssistant}
				switch {
				case n == 1:
					message.ToolCalls = calls
				case n == 2:
					defer close(returned)
					// A refused pair keeps the quota due and appends guidance after the tool results.
					seen := 0
					for _, result := range req.Messages {
						if result.Role != core.RoleTool {
							continue
						}
						if seen >= len(calls) || result.ToolCallID != calls[seen].ID || strings.Contains(fmt.Sprint(result.Content), "消息已发送") != tc.success {
							t.Errorf("unexpected delivery result: %+v", result)
						}
						seen++
					}
					if seen != len(calls) {
						t.Errorf("got %d tool results, want %d", seen, len(calls))
					}
					if !tc.success {
						message.Content = "<ignore_enforce_sticker />"
					}
				}
				return &core.ChatResponse{Message: message}, nil
			}}
			timeout := "3s"
			if tc.timeout {
				timeout = "250ms"
			}
			a, r, conn := stickerSocket(t, provider, timeout)
			store := r.assembly.services.stickers.store
			if err := store.Add(id, id+".gif", data); err != nil {
				t.Fatal(err)
			}
			if err := store.Update(id, "synthetic", []string{"synthetic"}); err != nil {
				t.Fatal(err)
			}
			if tc.pair {
				for range 4 {
					r.Engine.RecordBotTurn()
				}
			}
			// All numeric IDs are synthetic protocol fixtures.
			event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 21, Message: json.RawMessage(`"send"`)}
			if tc.temporary {
				event.Message = json.RawMessage(`"/tempchat send"`)
			}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			action := stickerAction(t, conn)
			raw, _ := json.Marshal(action.Params)
			var params struct {
				UserID  any `json:"user_id"`
				Message []struct {
					Type string
					Data map[string]any
				}
			}
			if json.Unmarshal(raw, &params) != nil || fmt.Sprint(params.UserID) != "12" || len(params.Message) != len(calls) {
				t.Fatalf("wrong target or chain: %s", raw)
			}
			image := params.Message[len(params.Message)-1]
			if image.Type != "image" || image.Data["file"] != "base64://"+base64.StdEncoding.EncodeToString(data) || (tc.pair && (params.Message[0].Type != "text" || params.Message[0].Data["text"] != "paired-text")) {
				t.Fatalf("wrong library image or order: %s", raw)
			}
			wantTools := len(calls)
			if tc.temporary {
				wantTools = 0
			}
			assertArchive := func(before bool) {
				t.Helper()
				rows, err := r.Engine.ToolHistory.Export(t.Context())
				if err != nil || len(rows) != wantTools {
					t.Fatalf("archive before=%v: %+v %v", before, rows, err)
				}
				for _, row := range rows {
					if strings.Contains(row.ModelResultRaw, "消息已发送") != (!before && tc.success) || (before && (!row.Restricted || row.State == "complete")) || (!before && row.State != "complete") {
						t.Fatalf("wrong tool archive before=%v: %+v", before, row)
					}
				}
				want := 0
				if !before && tc.success && !tc.temporary {
					want = 1
				}
				if got := stickerOutgoing(t, a); got != want {
					t.Fatalf("assistant archive before=%v got=%d want=%d", before, got, want)
				}
				_, found := r.Engine.Log().FindMessageRefByMessageID("private:12", "31")
				if found != (!before && tc.success) {
					t.Fatalf("wrong ACK reference before=%v found=%v", before, found)
				}
				visible := 0
				for _, message := range r.Engine.SessionManager.GetOrCreate("private:12").Snapshot() {
					if message.Role == string(core.RoleAssistant) {
						visible++
					}
				}
				if visible != want {
					t.Fatalf("session replies before=%v got=%d want=%d", before, visible, want)
				}
			}
			assertArchive(true)
			if !tc.timeout {
				stickerACK(t, conn, action, tc.success)
			}
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("missing model-visible delivery result")
			}
			session := r.Engine.SessionManager.GetOrCreate("private:12")
			barrier := session.ReserveSequenceTurn("sender:12", false, false)
			defer barrier.Done()
			barrier.Wait()
			assertArchive(false)
			if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			var extra model.OneBotAction
			if err := conn.ReadJSON(&extra); err == nil {
				t.Fatalf("duplicate or replayed send: %+v", extra)
			}
		})
	}
}

func TestPluginStickerOneBotCollection(t *testing.T) {
	data := []byte("GIF89a trusted private sticker")
	id := sticker.HashBytes(data)
	provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		message := core.ChatMessage{Role: core.RoleAssistant}
		if n%2 == 1 {
			message.ToolCalls = []core.ToolCall{{ID: fmt.Sprintf("collect-%d", n), Type: "function", Function: core.ToolCallFunction{Name: "steal_sticker", Arguments: `{}`}}}
		} else {
			result := req.Messages[len(req.Messages)-1]
			if result.Role != core.RoleTool || strings.Contains(fmt.Sprint(result.Content), id) != (n != 2) {
				t.Errorf("round %d collection result: %+v", n, result)
			}
			message.Content = "done"
		}
		return &core.ChatResponse{Message: message}, nil
	}}
	a, r, conn := stickerSocket(t, provider, "3s")
	if err := r.Scope.Config.Update("STICKER_ACTIVITY", "0", false); err != nil {
		t.Fatal(err)
	}
	// An unprivileged actor cannot collect. The administrator can still add
	// and then increment the same sticker while sending is disabled.
	for i, user := range []int64{13, 12, 12} {
		event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: user, MessageID: int32(21 + i),
			Message: json.RawMessage(`[{"type":"text","data":{"text":"collect"}},{"type":"image","data":{"sub_type":1,"file":"base64://` + base64.StdEncoding.EncodeToString(data) + `"}}]`)}
		if err := conn.WriteJSON(event); err != nil {
			t.Fatal(err)
		}
		action := stickerAction(t, conn)
		stickerACK(t, conn, action, true)
		barrier := r.Engine.SessionManager.GetOrCreate(fmt.Sprintf("private:%d", user)).ReserveSequenceTurn(fmt.Sprintf("sender:%d", user), false, false)
		barrier.Wait()
		barrier.Done()
		entries, err := sticker.ListSQLMetadata(a.m.db, a.instance)
		if err != nil || len(entries) != min(i, 1) || (i > 0 && (entries[0].ID != id || entries[0].Weight != i)) {
			t.Fatalf("collection round %d: entries=%+v err=%v", i, entries, err)
		}
	}
}

// Retire the provider after selection, while the actual outbound chain is
// under review. A stale invocation must not publish the prepared image.
type revokeStickerOnReview struct {
	selected chan struct{}
	resume   chan struct{}
}

func (c *revokeStickerOnReview) Classify(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
	if in.Stage == security.StageToolResult && strings.Contains(in.Content, "is_sticker") {
		select {
		case c.selected <- struct{}{}:
		case <-ctx.Done():
		}
		select {
		case <-c.resume:
		case <-ctx.Done():
		}
	}
	return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
}

func TestPluginStickerOneBotRevokedDuringReview(t *testing.T) {
	data := []byte("GIF89a synthetic-retired")
	id := sticker.HashBytes(data)
	provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		message := core.ChatMessage{Role: core.RoleAssistant, Content: "still available"}
		if n == 1 {
			message.Content = nil
			message.ToolCalls = []core.ToolCall{{ID: "retired", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: `{"id":"` + id + `"}`}}}
		} else {
			for _, tool := range req.Tools {
				if tool.Name == "send_sticker" || tool.Name == "steal_sticker" {
					t.Error("retired tool still visible")
				}
			}
		}
		return &core.ChatResponse{Message: message}, nil
	}}
	a, r, conn := stickerSocket(t, provider, "3s")
	store := r.assembly.services.stickers.store
	if err := store.Add(id, id+".gif", data); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(id, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	check := &revokeStickerOnReview{selected: make(chan struct{}, 1), resume: make(chan struct{})}
	r.Engine.Security = security.NewController(t.TempDir())
	r.Engine.Security.SetMode(security.ControlModeAggressive)
	r.Engine.Security.SetClassifier(check)
	if err := conn.WriteJSON(model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 21, Message: json.RawMessage(`"send"`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-check.selected:
		a.action("disable")
		close(check.resume)
	case <-time.After(4 * time.Second):
		close(check.resume)
		t.Fatal("sticker did not reach outbound review")
	}
	action := stickerAction(t, conn)
	body, _ := json.Marshal(action.Params)
	if !strings.Contains(string(body), "still available") || strings.Contains(string(body), "base64://") || stickerOutgoing(t, a) != 0 {
		t.Fatalf("retired sticker was sent or ordinary dialogue failed: %s", body)
	}
	stickerACK(t, conn, action, true)
}
