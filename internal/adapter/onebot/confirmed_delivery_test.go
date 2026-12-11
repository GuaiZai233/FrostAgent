package onebot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/gorilla/websocket"
)

func TestDetachedDeliveryChecksCancellationAfterAcquiringSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := newWSConnection(nil)
	defer conn.Close()
	conn.writeMu.Lock()
	result := make(chan error, 1)
	go func() { result <- conn.writeDetachedMessage(ctx, []byte("fixture")) }()
	cancel()
	conn.writeMu.Unlock()
	if err := <-result; !errors.Is(err, context.Canceled) || errors.Is(err, core.ErrDeliveryUnconfirmed) {
		t.Fatalf("pre-write cancellation must be definitive: %v", err)
	}
}

func TestConfirmedDeliveryUsesOneConnectionAndClassifiesACK(t *testing.T) {
	for _, status := range []string{"ok", "failed", "async", "missing"} {
		t.Run(status, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			actions := make(chan model.OneBotAction, 2)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				var action model.OneBotAction
				if ws.ReadJSON(&action) != nil {
					return
				}
				actions <- action
				if status == "missing" {
					cancel()
					return
				}
				_ = ws.WriteJSON(map[string]any{"echo": action.Echo, "status": status, "retcode": 0, "data": map[string]any{"message_id": 17}})
			}))
			defer server.Close()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			conn := newWSConnection(ws)
			defer conn.Close()
			if status == "ok" {
				conn.engine = newTestEngine(&mockLLMProvider{})
				conn.engine.Scope = newTestScopeWithEnv(t, map[string]string{"CHAT_HISTORY_GROUP_WHITELIST": "1234"})
				enableHistoryTest(t, conn.engine)
			}
			go func() {
				var response oneBotAPIResponse
				if ws.ReadJSON(&response) == nil {
					conn.deliverMessageResponse(strings.Trim(string(response.Echo), `"`), response)
				}
			}()
			mock := newWSConnection(nil)
			mock.mock = true
			adapter := &Adapter{conns: map[*wsConnection]struct{}{conn: {}, mock: {}}}
			err = adapter.SendConfirmed(ctx, core.OutgoingMessage{Platform: "qq", MessageType: "group", TargetID: "1234", Content: "[CQ:at,qq=all] literal text"})
			switch status {
			case "ok":
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.engine.ChatHistory.Flush(ctx); err != nil {
					t.Fatal(err)
				}
				if records, err := conn.engine.ChatHistory.Store.Export(ctx); err != nil || len(records) != 0 {
					t.Fatalf("detached message entered the dialogue archive: %+v %v", records, err)
				}
				if _, ok := conn.engine.Log().FindMessageRefByMessageID("group:1234", "17"); ok {
					t.Fatal("detached message was linked to a foreground reply")
				}
			case "failed":
				if err == nil || errors.Is(err, core.ErrDeliveryUnconfirmed) {
					t.Fatalf("expected definite failure, got %v", err)
				}
			default:
				if !errors.Is(err, core.ErrDeliveryUnconfirmed) {
					t.Fatalf("expected unconfirmed delivery, got %v", err)
				}
			}
			select {
			case action := <-actions:
				params := action.Params.(map[string]any)
				segment := params["message"].([]any)[0].(map[string]any)
				if action.Action != "send_group_msg" || params["group_id"] != float64(1234) || segment["type"] != "text" {
					t.Fatalf("unexpected OneBot action: %+v", action)
				}
			default:
				t.Fatal("expected one send to the real adapter")
			}
		})
	}
}
