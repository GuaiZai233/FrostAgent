package onebot

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

func newHiddenReceiptTestEngine(t *testing.T, alcyoneURL string, provider core.LLMProvider, hide bool) *llm.Engine {
	t.Helper()
	engine := newTestEngine(provider)
	engine.BillingClient = billing.NewClient(alcyoneURL, "synthetic-token", 2*time.Second)
	engine.BillingConfig = billing.Config{
		Enabled:          true,
		HideReceipt:      hide,
		BaseURL:          alcyoneURL,
		Timeout:          2 * time.Second,
		MaxOutputTokens:  2048,
		SafetyMultiplier: 1.2,
		ModelName:        "deepseek-chat",
	}
	return engine
}

func hiddenReceiptCounts(state *mockAlcyoneState) (reserve, commit, release int, actuals []int64) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.reserveCount, state.commitCount, state.releaseCount, append([]int64(nil), state.committedActuals...)
}

func waitForHiddenReceiptCommits(t *testing.T, state *mockAlcyoneState, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, commit, _, _ := hiddenReceiptCounts(state)
		if commit >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d committed charges", want)
}

func readHiddenReceiptAction(t *testing.T, conn *websocket.Conn) model.OneBotAction {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var action model.OneBotAction
	if err := conn.ReadJSON(&action); err != nil {
		t.Fatalf("read OneBot action: %v", err)
	}
	return action
}

func ackHiddenReceiptAction(t *testing.T, conn *websocket.Conn, action model.OneBotAction) {
	t.Helper()
	if err := conn.WriteJSON(map[string]any{
		"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 9001},
	}); err != nil {
		t.Fatal(err)
	}
}

func hiddenReceiptMessage(t *testing.T, action model.OneBotAction) string {
	t.Helper()
	params, ok := action.Params.(map[string]any)
	if !ok {
		t.Fatalf("unexpected action params type: %T", action.Params)
	}
	message, _ := params["message"].(string)
	return message
}

func assertNoHiddenReceiptDetails(t *testing.T, message string) {
	t.Helper()
	for _, forbidden := range []string{"本次消耗", "片雪花 (", "输入:", "输出:", "剩余余额", "❄️"} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("hidden receipt leaked %q: %s", forbidden, message)
		}
	}
}

func TestOneBotHiddenReceiptStillBillsNormalReply(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	provider := &mockLLMProvider{responses: []*core.ChatResponse{{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: "正常的回复正文"},
		Usage:   &core.Usage{PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200},
	}}}
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, provider, true)
	var balanceCalls atomic.Int32
	state.mu.Lock()
	state.balanceHandler = func(w http.ResponseWriter, _ *http.Request) {
		balanceCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{
			Exists: true, Platform: "qq", ExternalID: "987654", BalanceMinor: 10000,
		}})
	}
	state.mu.Unlock()
	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(model.OneBotEvent{
		SelfID: 123456, PostType: "message", MessageType: "private", UserID: 987654, MessageID: 101,
		Message: json.RawMessage(`[{"type":"text","data":{"text":"你好"}}]`),
	}); err != nil {
		t.Fatal(err)
	}
	action := readHiddenReceiptAction(t, conn)
	if action.Action != "send_private_msg" {
		t.Fatalf("unexpected action: %s", action.Action)
	}
	message := hiddenReceiptMessage(t, action)
	if !strings.Contains(message, "正常的回复正文") {
		t.Fatalf("normal reply was lost: %s", message)
	}
	assertNoHiddenReceiptDetails(t, message)
	ackHiddenReceiptAction(t, conn, action)
	waitForHiddenReceiptCommits(t, state, 1)
	reserve, commit, release, actuals := hiddenReceiptCounts(state)
	if reserve != 1 || commit != 1 || release != 0 || len(actuals) != 1 || actuals[0] <= 0 {
		t.Fatalf("billing did not settle normally: reserve=%d commit=%d release=%d actuals=%v", reserve, commit, release, actuals)
	}
	assertNoOneBotOutput(t, conn, 400*time.Millisecond)
	if got := balanceCalls.Load(); got != 1 {
		t.Fatalf("hidden normal reply refreshed balance %d times, want 1", got)
	}
}

func TestOneBotHiddenReceiptKeepsWelcomeGrantNotice(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	state.reserveHandler = func(w http.ResponseWriter, _ *http.Request) {
		state.reserveCount++
		json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
			ReservationID: "res_welcome_hidden", UserUID: "synthetic_user",
			Decision: billing.DecisionWelcome, Status: billing.StatusWelcome,
			ReservedMinor: 200, BalanceMinor: 10000,
		}})
	}
	provider := &mockLLMProvider{responses: []*core.ChatResponse{{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: "欢迎使用"},
		Usage:   &core.Usage{PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200},
	}}}
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, provider, true)
	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(model.OneBotEvent{
		SelfID: 123456, PostType: "message", MessageType: "private", UserID: 987654, MessageID: 102,
		Message: json.RawMessage(`[{"type":"text","data":{"text":"你好"}}]`),
	}); err != nil {
		t.Fatal(err)
	}
	action := readHiddenReceiptAction(t, conn)
	message := hiddenReceiptMessage(t, action)
	if !strings.Contains(message, "欢迎使用") || !strings.Contains(message, "🎉 首次对话赠送 100.00 片雪花！") {
		t.Fatalf("welcome notice or reply missing: %s", message)
	}
	assertNoHiddenReceiptDetails(t, message)
	ackHiddenReceiptAction(t, conn, action)
	reserve, commit, release, _ := hiddenReceiptCounts(state)
	if reserve != 1 || commit != 0 || release != 0 {
		t.Fatalf("unexpected welcome billing: reserve=%d commit=%d release=%d", reserve, commit, release)
	}
	assertNoOneBotOutput(t, conn, 300*time.Millisecond)
}

func TestOneBotHiddenReceiptDoesNotSendEmptyMessage(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	provider := &mockLLMProvider{responses: []*core.ChatResponse{{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: ""},
		Usage:   &core.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
	}}}
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, provider, true)
	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(model.OneBotEvent{
		SelfID: 123456, PostType: "message", MessageType: "private", UserID: 987654, MessageID: 103,
		Message: json.RawMessage(`[{"type":"text","data":{"text":"空回复"}}]`),
	}); err != nil {
		t.Fatal(err)
	}
	waitForHiddenReceiptCommits(t, state, 1)
	reserve, commit, release, actuals := hiddenReceiptCounts(state)
	if reserve != 1 || commit != 1 || release != 0 || len(actuals) != 1 || actuals[0] <= 0 {
		t.Fatalf("billing did not settle normally: reserve=%d commit=%d release=%d actuals=%v", reserve, commit, release, actuals)
	}
	assertNoOneBotOutput(t, conn, 400*time.Millisecond)
}

func TestOneBotHiddenReceiptKeepsInsufficientFundsNotice(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	state.reserveHandler = func(w http.ResponseWriter, _ *http.Request) {
		state.reserveCount++
		w.WriteHeader(http.StatusPaymentRequired)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"code": "insufficient_funds", "message": "insufficient snowflake balance",
		}})
	}
	state.balanceHandler = func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{
			Exists: true, Platform: "qq", ExternalID: "987654", BalanceMinor: 5,
		}})
	}
	provider := &mockLLMProvider{}
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, provider, true)
	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(model.OneBotEvent{
		SelfID: 123456, PostType: "message", MessageType: "private", UserID: 987654, MessageID: 104,
		Message: json.RawMessage(`[{"type":"text","data":{"text":"余额不足测试"}}]`),
	}); err != nil {
		t.Fatal(err)
	}
	action := readHiddenReceiptAction(t, conn)
	message := hiddenReceiptMessage(t, action)
	if !strings.Contains(message, "余额不足") || !strings.Contains(message, "0.05 片") {
		t.Fatalf("insufficient funds notice was lost: %s", message)
	}
	if strings.Contains(message, "本次消耗") {
		t.Fatalf("hidden receipt leaked consumption details: %s", message)
	}
	ackHiddenReceiptAction(t, conn, action)
	provider.mu.Lock()
	requests := provider.reqCount
	provider.mu.Unlock()
	if requests != 0 {
		t.Fatalf("insufficient funds must not call the model, calls=%d", requests)
	}
	assertNoOneBotOutput(t, conn, 300*time.Millisecond)
}

func TestOneBotHiddenReceiptSuppressesDeferredInheritedReceipt(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var calls atomic.Int32
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		calls.Add(1)
		close(started)
		<-release
		return &core.ChatResponse{
			Message: core.ChatMessage{Role: core.RoleAssistant, Content: "discarded-old-answer"},
			Usage:   &core.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
		}, nil
	}), true)
	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	write := func(id int32, raw json.RawMessage) {
		t.Helper()
		if err := conn.WriteJSON(model.OneBotEvent{PostType: "message", MessageType: "private", UserID: 11, MessageID: id, Message: raw}); err != nil {
			t.Fatal(err)
		}
	}
	write(1, json.RawMessage(`"first"`))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not start")
	}
	oversize, err := json.Marshal(strings.Repeat("x", 30001))
	if err != nil {
		t.Fatal(err)
	}
	write(2, oversize)
	rejection := readHiddenReceiptAction(t, conn)
	message := hiddenReceiptMessage(t, rejection)
	if !strings.Contains(message, "单条消息长度过长") {
		t.Fatalf("rejection notice was lost: %s", message)
	}
	assertNoHiddenReceiptDetails(t, message)
	ackHiddenReceiptAction(t, conn, rejection)
	releaseOnce.Do(func() { close(release) })
	waitForHiddenReceiptCommits(t, state, 1)
	reserve, commit, releaseCount, actuals := hiddenReceiptCounts(state)
	if calls.Load() != 1 || reserve != 1 || commit != 1 || releaseCount != 0 || len(actuals) != 1 || actuals[0] <= 0 {
		t.Fatalf("billing did not settle normally: calls=%d reserve=%d commit=%d release=%d actuals=%v", calls.Load(), reserve, commit, releaseCount, actuals)
	}
	assertNoOneBotOutput(t, conn, 500*time.Millisecond)
}

func TestWSTempChatHiddenReceiptSilentBilledRunSendsNothing(t *testing.T) {
	alcyoneSrv, state := mockAlcyoneBillingServer(t)
	defer alcyoneSrv.Close()
	provider := &mockLLMProvider{responses: []*core.ChatResponse{{
		Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
			ID: "call_silent_hidden", Type: "function", Function: core.ToolCallFunction{Name: llm.StaySilentToolName, Arguments: `{}`},
		}}},
		Usage: &core.Usage{PromptTokens: 200, CompletionTokens: 50, TotalTokens: 250},
	}}}
	engine := newHiddenReceiptTestEngine(t, alcyoneSrv.URL, provider, true)
	engine.ToolRegistry[llm.StaySilentToolName] = tools.StaySilentTool()
	engine.Security = security.NewController(t.TempDir())
	defer engine.Cancel()
	session := engine.SessionManager.GetOrCreate("private:202")
	session.AddMessageAtEpoch(core.ChatMessage{Role: core.RoleUser, Content: "synthetic-earlier"}, 0)

	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(tempChatEvent("private", `[{"type":"text","data":{"text":"/tempchat 悄悄问一下"}}]`)); err != nil {
		t.Fatal(err)
	}
	waitForHiddenReceiptCommits(t, state, 1)
	reserve, commit, release, actuals := hiddenReceiptCounts(state)
	if reserve != 1 || commit != 1 || release != 0 || len(actuals) != 1 || actuals[0] <= 0 {
		t.Fatalf("temp chat billing did not settle normally: reserve=%d commit=%d release=%d actuals=%v", reserve, commit, release, actuals)
	}
	assertNoOneBotOutput(t, conn, 500*time.Millisecond)
	if history := session.Snapshot(); len(history) != 1 || history[0].Content != "synthetic-earlier" {
		t.Fatalf("temporary conversation changed history: %+v", history)
	}
}
