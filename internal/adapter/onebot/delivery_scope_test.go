package onebot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/gorilla/websocket"
)

func TestDetachedWriteRejectsRetiredConnection(t *testing.T) {
	// The parent can retire before the heartbeat goroutine closes the socket.
	scope := newTestScopeWithEnv(t, nil)
	defer scope.Cancel()
	upgrader := websocket.Upgrader{}
	peer := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws, err := upgrader.Upgrade(w, r, nil); err == nil {
			peer <- ws
		}
	}))
	defer server.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer (<-peer).Close()
	conn := newWSConnection(ws, scope)
	defer conn.Close()
	conn.writeMu.Lock()
	result := make(chan error, 1)
	go func() { result <- conn.writeDetachedMessage(t.Context(), []byte("fixture")) }()
	scope.Cancel()
	conn.writeMu.Unlock()
	if err := <-result; !errors.Is(err, context.Canceled) || errors.Is(err, core.ErrDeliveryUnconfirmed) {
		t.Fatalf("retired connection allowed a write or returned an uncertain result: %v", err)
	}
}

func TestOneBotDeliveryScopeStopsForwardHandshake(t *testing.T) {
	started := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	scope := newTestScopeWithEnv(t, nil)
	defer scope.Cancel()
	a := NewDeliveryAdapter(scope)
	defer a.CloseConnections()
	a.ConfigureConnection(wsclient.Config{Mode: wsclient.Forward, URL: "ws" + strings.TrimPrefix(server.URL, "http")})
	done := make(chan struct{})
	go func() { defer close(done); a.RunClient(t.Context()) }()
	waitOneBotClient(t, started)
	scope.Cancel()
	waitOneBotClient(t, done)
	scope.Wait()
	restarted := make(chan struct{})
	go func() { defer close(restarted); a.RunClient(t.Context()) }()
	waitOneBotClient(t, restarted)
	if len(started) != 0 || a.ConnectionCount() != 0 {
		t.Fatal("forward client restarted after retirement")
	}
}

func TestOneBotScopedDelivery(t *testing.T) {
	const origin = "https://fixture.invalid"
	scope := newTestScopeWithEnv(t, nil)
	defer scope.Cancel()
	t.Setenv("WS_ALLOWED_ORIGINS", origin)
	global, err := instanceconfig.Open(filepath.Join(t.TempDir(), ".env"), true)
	if err != nil {
		t.Fatal(err)
	}
	scope.Global = global
	if scope.Getenv("WS_ALLOWED_ORIGINS") != origin {
		t.Fatal("missing allowed origin in the runtime scope")
	}
	adapter := NewDeliveryAdapter(scope)
	adapter.ConfigureConnection(wsclient.Config{InboundToken: "fixture-token"})
	inbound := make(adminMetadataDispatcher, 1)
	adapter.SetIncomingDispatcher(inbound)
	server := httptest.NewServer(adapter.Handler())
	defer server.Close()
	defer adapter.CloseConnections()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	dial := func(from, auth string, want int) *websocket.Conn {
		t.Helper()
		ws, res, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {from}, "Authorization": {auth}})
		if ws != nil {
			t.Cleanup(func() { _ = ws.Close() })
		}
		if res != nil {
			defer res.Body.Close()
		}
		if res == nil || res.StatusCode != want || (err == nil) != (want == http.StatusSwitchingProtocols) {
			t.Fatalf("handshake, want %d, got %v, %v", want, res, err)
		}
		return ws
	}
	dial(origin, "", http.StatusUnauthorized)
	dial("https://other.invalid", "Bearer fixture-token", http.StatusForbidden)
	ws := dial(origin, "Bearer fixture-token", http.StatusSwitchingProtocols)
	for deadline := time.Now().Add(3 * time.Second); !adapter.AwarenessReady(); {
		if time.Now().After(deadline) {
			t.Fatal("connection was not registered")
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ack := make(chan error, 1)
	go func() {
		ack <- adapter.SendConfirmed(ctx, core.OutgoingMessage{Platform: "qq", MessageType: "private", TargetID: "22", Content: "fixture"})
	}()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	var action model.OneBotAction
	if err := ws.ReadJSON(&action); err != nil || action.Action != "send_private_msg" {
		t.Fatalf("missing scheduled action: %v %v", action, err)
	}
	// Only action responses may enter the adapter without a dialogue consumer.
	event := privateEvent(22, 1)
	event.PostType = "message"
	if err := ws.WriteJSON(event); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(map[string]any{"echo": action.Echo, "status": "ok", "retcode": 0}); err != nil {
		t.Fatal(err)
	}
	if err := <-ack; err != nil {
		t.Fatal(err)
	}
	scope.Cancel()
	stopped := make(chan struct{})
	go func() { scope.Wait(); close(stopped) }()
	waitOneBotClient(t, stopped)
	if adapter.ConnectionCount() != 0 || len(inbound) != 0 {
		t.Fatalf("remaining connections=%d forwarded events=%d", adapter.ConnectionCount(), len(inbound))
	}
	dial(origin, "Bearer fixture-token", http.StatusServiceUnavailable)
}
