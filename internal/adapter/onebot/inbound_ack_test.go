package onebot

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/gorilla/websocket"
)

// Block a synchronous intake step without relying on VM timings or build tags.
type pausedIntake struct {
	seen   chan string
	resume chan struct{}
}

func (*pausedIntake) IsConfigured() bool { return true }
func (*pausedIntake) IsEnabled() bool    { return true }
func (d *pausedIntake) DispatchIncoming(ctx context.Context, msg core.IncomingMessage) error {
	if msg.MessageType == "group" {
		d.seen <- msg.ID
		select {
		case <-d.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestOneBotACKDuringPausedIntake(t *testing.T) {
	for _, scenario := range []string{"resume", "close"} {
		t.Run(scenario, func(t *testing.T) {
			engine := newTestEngine(&mockLLMProvider{responses: []*core.ChatResponse{
				{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "confirmed reply"}},
			}})
			engine.Scope = newTestScopeWithEnv(t, map[string]string{
				"ENABLE_THINKING_STATUS": "false", "GROUP_REPLY_ON_MENTION": "false", "ONEBOT_ACTION_TIMEOUT": "2s",
			})
			probe := observeDeliveries(t, engine)
			adapter := NewAdapter(engine)
			gate := &pausedIntake{seen: make(chan string, 3), resume: make(chan struct{})}
			adapter.SetIncomingDispatcher(gate)
			server := httptest.NewServer(adapter.Handler())
			defer server.Close()
			defer func() {
				adapter.CloseConnections()
				engine.Scope.Cancel()
				engine.Scope.Wait()
			}()
			peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			write := func(frame any) {
				t.Helper()
				if err := peer.WriteJSON(frame); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(want string) {
				t.Helper()
				select {
				case got := <-gate.seen:
					if got != want {
						t.Fatalf("received message %s, want %s", got, want)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("missing message %s", want)
				}
			}

			event := model.OneBotEvent{PostType: "message", MessageType: "private", UserID: 12, SelfID: 11, MessageID: 1, Message: json.RawMessage(`"fixture"`)}
			write(event)
			var action model.OneBotAction
			_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err := peer.ReadJSON(&action); err != nil || action.Action != "send_private_msg" {
				t.Fatalf("expected a private reply, got %+v, err=%v", action, err)
			}
			probe.check(t, nil, 0)
			event.MessageType, event.GroupID, event.MessageID = "group", 13, 2
			write(event)
			expect("2")
			for _, id := range []int32{3, 4} {
				event.MessageID = id
				write(event)
			}
			ack := map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 15}}
			write(ack)
			write(ack)
			// The ACK follows both queued frames on the same socket. It must
			// commit once while message 2 is still blocked in the dispatcher.
			probe.expect(t, observation.MessageSent)
			session := engine.SessionManager.GetOrCreate("private:12")
			waitTurnEnd(t, session, 12)
			if got := assistantTexts(session); len(got) != 1 || got[0] != "confirmed reply" {
				t.Fatalf("confirmed assistant history: %q", got)
			}
			select {
			case id := <-gate.seen:
				t.Fatalf("message %s bypassed paused intake", id)
			default:
			}
			if scenario == "resume" {
				// A peer EOF preserves already received events, whereas explicit
				// adapter shutdown cancels the dispatcher and its queued events.
				_ = peer.Close()
				close(gate.resume)
				expect("3")
				expect("4")
			} else {
				adapter.CloseConnections()
			}
			engine.Scope.Wait()
			if adapter.ConnectionCount() != 0 || len(gate.seen) != 0 {
				t.Fatal("connection or queued intake survived close")
			}
			probe.barrier(t)
		})
	}
}
