package onebot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

// scriptedTurn describes one conversation turn: the model calls each tool in
// order (one provider round per call) and then answers with finalContent.
type scriptedTurn struct {
	event        model.OneBotEvent
	toolCalls    []core.ToolCall
	finalContent string
	// wantSends is the exact number of send actions the turn must emit.
	wantSends int
	// acks overrides the platform response of a send, by zero-based index.
	// A present nil response simulates an ACK timeout.
	acks map[int]map[string]any
	// beforeACK runs after the send at index is captured, before it is acknowledged.
	beforeACK func(index int)
	// prepare adjusts the engine before the turn starts.
	prepare func(*llm.Engine)
}

type scriptedResult struct {
	session *llm.SessionContext
	sent    []model.OneBotAction
}

// runScriptedTurn drives the turn over a real WebSocket, bounds every read, and
// returns only after the turn has ended, so history is final when inspected.
func runScriptedTurn(t *testing.T, spec scriptedTurn) scriptedResult {
	t.Helper()
	responses := make([]*core.ChatResponse, 0, len(spec.toolCalls)+1)
	for _, call := range spec.toolCalls {
		responses = append(responses, &core.ChatResponse{
			Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}},
			Usage:   &core.Usage{PromptTokens: 50, CompletionTokens: 20, TotalTokens: 70},
		})
	}
	responses = append(responses, &core.ChatResponse{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: spec.finalContent},
		Usage:   &core.Usage{PromptTokens: 80, CompletionTokens: 30, TotalTokens: 110},
	})
	engine := newTestEngine(&mockLLMProvider{responses: responses})
	engine.ToolRegistry["send_message"] = tools.SendMsgTool()
	engine.ToolRegistry["qq_extend_messages"] = tools.QQTool()
	if spec.prepare != nil {
		spec.prepare(engine)
	}
	srv, wsURL := startReplyWSTestServer(t, engine)
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WebSocket 连接失败: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	event := spec.event
	event.PostType = "message"
	eventBytes, _ := json.Marshal(event)
	if err := conn.WriteMessage(websocket.TextMessage, eventBytes); err != nil {
		t.Fatalf("发送事件失败: %v", err)
	}

	var sent []model.OneBotAction
	deadline := time.Now().Add(10 * time.Second)
	for len(sent) < spec.wantSends {
		conn.SetReadDeadline(deadline)
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("读取 action 失败(已发送 %d/%d 条): %v", len(sent), spec.wantSends, err)
		}
		var action model.OneBotAction
		if err := json.Unmarshal(raw, &action); err != nil || action.Echo == "" {
			t.Fatalf("解析 action 失败: err=%v raw=%s", err, raw)
		}
		response := map[string]any{"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 9000 + len(sent)}}
		switch action.Action {
		case "get_group_info":
			response["data"] = map[string]any{"group_id": event.GroupID, "group_name": "归档测试群"}
		default:
			index := len(sent)
			sent = append(sent, action)
			override, hasOverride := spec.acks[index]
			if spec.beforeACK != nil {
				spec.beforeACK(index)
			}
			if hasOverride && override == nil {
				continue
			}
			for key, value := range override {
				response[key] = value
			}
		}
		response["echo"] = action.Echo
		body, _ := json.Marshal(response)
		if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
			t.Fatalf("发送 ACK 失败: %v", err)
		}
	}

	key := "private:" + strconv.FormatInt(event.UserID, 10)
	if event.MessageType == "group" {
		key = "group:" + strconv.FormatInt(event.GroupID, 10)
	}
	session := engine.SessionManager.GetOrCreate(key)
	waitTurnEnd(t, session, event.UserID)

	// The server writes every send before the turn ends, so an unexpected extra
	// send is already readable here.
	conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, raw, err := conn.ReadMessage(); err == nil {
		var extra model.OneBotAction
		_ = json.Unmarshal(raw, &extra)
		if extra.Action != "get_group_info" {
			t.Fatalf("多余的发送: %s", raw)
		}
	}
	return scriptedResult{session: session, sent: sent}
}

// waitTurnEnd returns once every turn already queued in the sender's lane (where
// the adapter reserves real messages) has fully finished, which is after the
// turn's history commit. The waiter is queued without interrupting anything.
func waitTurnEnd(t *testing.T, session *llm.SessionContext, userID int64) {
	t.Helper()
	turn := session.ReserveSequenceTurn("sender:"+strconv.FormatInt(userID, 10), false, false)
	defer turn.Done()
	done := make(chan struct{})
	go func() {
		turn.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("回合没有在期限内结束")
	}
}

func toolCall(id, name string, arguments map[string]any) core.ToolCall {
	encoded, _ := json.Marshal(arguments)
	return core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: string(encoded)}}
}

// runInterimThenFinalTurn drives one private turn: send_message delivers the
// interim messages (ACKed ok), then the model's final reply is delivered and
// ACKed with finalACK. A nil finalACK means no final send is expected (an empty
// or placeholder final).
func runInterimThenFinalTurn(t *testing.T, userID int64, messageID int32, interim []map[string]any, finalContent string, finalACK map[string]any) *llm.SessionContext {
	t.Helper()
	spec := scriptedTurn{
		event: model.OneBotEvent{
			SelfID: 123456, MessageType: "private", UserID: userID, MessageID: messageID,
			Message: json.RawMessage(`[{"type":"text","data":{"text":"开始任务"}}]`),
		},
		toolCalls:    []core.ToolCall{toolCall("call_interim_1", "send_message", map[string]any{"messages": interim})},
		finalContent: finalContent,
		wantSends:    1,
	}
	if finalACK != nil {
		spec.wantSends = 2
		spec.acks = map[int]map[string]any{1: finalACK}
	}
	return runScriptedTurn(t, spec).session
}

func groupEvent(base int64, text string) model.OneBotEvent {
	return model.OneBotEvent{
		SelfID: base, MessageType: "group", GroupID: base + 1, UserID: base + 2, MessageID: int32(base + 3),
		Message: json.RawMessage(fmt.Sprintf(`[{"type":"at","data":{"qq":"%d"}},{"type":"text","data":{"text":%q}}]`, base, text)),
	}
}

// bodyOf returns the decoration and text of one outbound message.
func bodyOf(t *testing.T, action model.OneBotAction) (decoration []string, text string) {
	t.Helper()
	params, _ := action.Params.(map[string]any)
	switch message := params["message"].(type) {
	case string:
		return nil, message
	case []any:
		for _, item := range message {
			segment, _ := item.(map[string]any)
			data, _ := segment["data"].(map[string]any)
			switch segment["type"] {
			case "reply":
				decoration = append(decoration, fmt.Sprintf("reply:%v", data["id"]))
			case "at":
				decoration = append(decoration, fmt.Sprintf("at:%v", data["qq"]))
			case "text":
				text += fmt.Sprint(data["text"])
			}
		}
		return decoration, text
	}
	t.Fatalf("意外的消息体: %#v", params["message"])
	return nil, ""
}

// A plain message sent through qq_extend_messages is a delivery like any other:
// a final that renders the same text restates it, so history keeps one entry.
func TestWS_QQExtendPlainDeliveryRestatedByFinalIsNotDuplicated(t *testing.T) {
	result := runScriptedTurn(t, scriptedTurn{
		event: model.OneBotEvent{
			SelfID: 123456, MessageType: "private", UserID: 113001, MessageID: 2001,
			Message: json.RawMessage(`[{"type":"text","data":{"text":"开始任务"}}]`),
		},
		toolCalls: []core.ToolCall{toolCall("call_qq_1", "qq_extend_messages", map[string]any{
			"action":    "send",
			"arguments": map[string]any{"messages": plainChain("完成")},
		})},
		finalContent: "完成",
		wantSends:    2,
	})
	for i, action := range result.sent {
		if _, text := bodyOf(t, action); text != "完成" {
			t.Fatalf("send %d text=%q", i, text)
		}
	}
	if got := assistantTexts(result.session); len(got) != 1 {
		t.Fatalf("assistant history=%q want one entry for the restated final", got)
	}
}

// Group auto-@ with split replies: the tool sends an @-decorated A and then a
// bare B, and the final is the same two messages (@A, bare B). It is a
// restatement, so history keeps the final once instead of three entries.
func TestWS_GroupSplitFinalMatchingDecoratedAndBareDeliveries(t *testing.T) {
	t.Setenv("ENABLE_AT_IN_GROUP_MSG", "true")
	t.Setenv("ENABLE_MULTI_SEGMENT_REPLY", "true")
	event := groupEvent(710000, "开始")
	result := runScriptedTurn(t, scriptedTurn{
		event: event,
		toolCalls: []core.ToolCall{
			toolCall("call_g_1", "send_message", map[string]any{"messages": plainChain("甲")}),
			toolCall("call_g_2", "send_message", map[string]any{"messages": plainChain("乙"), "use_frostagent_decoration": false}),
		},
		finalContent: "甲\n\n乙",
		wantSends:    4,
	})
	at := "at:" + strconv.FormatInt(event.UserID, 10)
	want := []struct {
		decoration string
		text       string
	}{{at, " 甲"}, {"", "乙"}, {at, " 甲"}, {"", "乙"}}
	for i, action := range result.sent {
		decoration, text := bodyOf(t, action)
		got := ""
		if len(decoration) > 0 {
			got = decoration[0]
		}
		if got != want[i].decoration || text != want[i].text {
			t.Fatalf("send %d decoration=%v text=%q want %+v", i, decoration, text, want[i])
		}
	}
	if got := assistantTexts(result.session); len(got) != 1 || got[0] != "甲\n\n乙" {
		t.Fatalf("assistant history=%q want the restated final once", got)
	}
}

// Decoration is hot-reloadable: switching it off after capturing the interim
// delivery but before ACKing it makes the final render differently, so both
// messages stay in history.
func TestWS_GroupDecorationToggledBeforeFinalKeepsBoth(t *testing.T) {
	t.Setenv("ENABLE_AT_IN_GROUP_MSG", "true")
	event := groupEvent(711000, "开始")
	result := runScriptedTurn(t, scriptedTurn{
		event:        event,
		toolCalls:    []core.ToolCall{toolCall("call_h_1", "send_message", map[string]any{"messages": plainChain("好的")})},
		finalContent: "好的",
		wantSends:    2,
		beforeACK: func(index int) {
			if index == 0 {
				t.Setenv("ENABLE_AT_IN_GROUP_MSG", "false")
			}
		},
	})
	if decoration, _ := bodyOf(t, result.sent[0]); len(decoration) == 0 {
		t.Fatalf("first delivery should carry the @ decoration: %+v", result.sent[0])
	}
	if decoration, text := bodyOf(t, result.sent[1]); len(decoration) != 0 || text != "好的" {
		t.Fatalf("final should be bare after the toggle: decoration=%v text=%q", decoration, text)
	}
	if got := assistantTexts(result.session); len(got) != 2 {
		t.Fatalf("assistant history=%q want both messages kept", got)
	}
}

// A delivery sent without decoration and a decorated final with the same text
// are different on screen: history keeps both.
func TestWS_GroupUndecoratedDeliveryIsNotRestatedByDecoratedFinal(t *testing.T) {
	t.Setenv("ENABLE_AT_IN_GROUP_MSG", "true")
	event := groupEvent(712000, "开始")
	result := runScriptedTurn(t, scriptedTurn{
		event: event,
		toolCalls: []core.ToolCall{
			toolCall("call_u_1", "send_message", map[string]any{"messages": plainChain("好的"), "use_frostagent_decoration": false}),
		},
		finalContent: "好的",
		wantSends:    2,
	})
	if decoration, _ := bodyOf(t, result.sent[0]); len(decoration) != 0 {
		t.Fatalf("delivery must be bare: %v", decoration)
	}
	if decoration, _ := bodyOf(t, result.sent[1]); len(decoration) != 1 || decoration[0] != "at:"+strconv.FormatInt(event.UserID, 10) {
		t.Fatalf("final must @ the sender: %v", decoration)
	}
	if got := assistantTexts(result.session); len(got) != 2 {
		t.Fatalf("assistant history=%q want both messages kept", got)
	}
}

// After an @ the platform text is normalized to one separating space, so
// "你好" and "  你好" render identically and the final restates the delivery.
func TestWS_GroupMentionSpacingComparesAsRendered(t *testing.T) {
	t.Setenv("ENABLE_AT_IN_GROUP_MSG", "true")
	event := groupEvent(713000, "开始")
	result := runScriptedTurn(t, scriptedTurn{
		event:        event,
		toolCalls:    []core.ToolCall{toolCall("call_s_1", "send_message", map[string]any{"messages": plainChain("你好")})},
		finalContent: "  你好",
		wantSends:    2,
	})
	first, firstText := bodyOf(t, result.sent[0])
	second, secondText := bodyOf(t, result.sent[1])
	if len(first) != 1 || len(second) != 1 || firstText != " 你好" || secondText != " 你好" {
		t.Fatalf("both messages should render identically: %v %q / %v %q", first, firstText, second, secondText)
	}
	if got := assistantTexts(result.session); len(got) != 1 {
		t.Fatalf("assistant history=%q want one entry for the restated final", got)
	}
}

func privateEvent(userID int64, messageID int32) model.OneBotEvent {
	return model.OneBotEvent{
		SelfID: 123456, MessageType: "private", UserID: userID, MessageID: messageID,
		Message: json.RawMessage(`[{"type":"text","data":{"text":"开始任务"}}]`),
	}
}

// A literal CQ code in an explicit text segment is shown as text, but the same
// string as an ordinary final is parsed by the platform into a face: different
// on screen, so both stay in history.
func TestWS_LiteralCQTextDeliveryIsNotRestatedByPlainFinal(t *testing.T) {
	const code = "[CQ:face,id=178]"
	result := runScriptedTurn(t, scriptedTurn{
		event: privateEvent(113101, 2101),
		toolCalls: []core.ToolCall{toolCall("call_cq_1", "qq_extend_messages", map[string]any{
			"action":    "send",
			"arguments": map[string]any{"messages": plainChain(code)},
		})},
		finalContent: code,
		wantSends:    2,
	})
	if _, text := bodyOf(t, result.sent[0]); text != code {
		t.Fatalf("delivery should carry the literal text, got %q", text)
	}
	if got := assistantTexts(result.session); len(got) != 2 {
		t.Fatalf("assistant history=%q want both messages kept", got)
	}
}

// The billing receipt rides on the final but is not model output, so plain and
// structured finals that restate a delivery are treated alike.
func TestWS_BillingReceiptDoesNotDefeatRestatement(t *testing.T) {
	for i, final := range []string{"完成", `{"messages":[{"type":"plain","text":"完成"}]}`} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			alcyone, _ := mockAlcyoneBillingServer(t)
			defer alcyone.Close()
			result := runScriptedTurn(t, scriptedTurn{
				event:        privateEvent(113201+int64(i), 2201+int32(i)),
				toolCalls:    []core.ToolCall{toolCall("call_b_1", "send_message", map[string]any{"messages": plainChain("完成")})},
				finalContent: final,
				wantSends:    2,
				prepare: func(engine *llm.Engine) {
					engine.BillingClient = billing.NewClient(alcyone.URL, "test-token", 2*time.Second)
					engine.BillingConfig = billing.Config{
						Enabled: true, BaseURL: alcyone.URL, Timeout: 2 * time.Second,
						MaxOutputTokens: 2048, SafetyMultiplier: 1.2, ModelName: "deepseek-chat",
					}
				},
			})
			if _, text := bodyOf(t, result.sent[1]); !strings.HasPrefix(text, "完成") || text == "完成" {
				t.Fatalf("final should carry the billing receipt, got %q", text)
			}
			if got := assistantTexts(result.session); len(got) != 1 {
				t.Fatalf("assistant history=%q want one entry for the restated final", got)
			}
		})
	}
}

// A structured plain final that needs native QQ delivery is sent through the
// same path as any other final, and what it rendered still decides whether it
// restates the delivery.
func TestWS_NativeFinalRestatingDeliveryIsNotDuplicated(t *testing.T) {
	result := runScriptedTurn(t, scriptedTurn{
		event:        privateEvent(113301, 2301),
		toolCalls:    []core.ToolCall{toolCall("call_n_1", "send_message", map[string]any{"messages": plainChain("done")})},
		finalContent: `{"messages":[{"type":"plain","text":"done","name":"x"}]}`,
		wantSends:    2,
	})
	for i, action := range result.sent {
		if _, text := bodyOf(t, action); text != "done" {
			t.Fatalf("send %d text=%q", i, text)
		}
	}
	if got := assistantTexts(result.session); len(got) != 1 {
		t.Fatalf("assistant history=%q want one entry for the restated final", got)
	}
}

// Contract: an unsplit final that is the delivered texts joined by one or two
// newlines restates them.
func TestWS_UnsplitFinalJoiningDeliveriesIsARestatement(t *testing.T) {
	for i, final := range []string{"甲\n乙", "甲\n\n乙"} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			result := runScriptedTurn(t, scriptedTurn{
				event: privateEvent(113401+int64(i), 2401+int32(i)),
				toolCalls: []core.ToolCall{
					toolCall("call_m_1", "send_message", map[string]any{"messages": plainChain("甲")}),
					toolCall("call_m_2", "send_message", map[string]any{"messages": plainChain("乙")}),
				},
				finalContent: final,
				wantSends:    3,
			})
			if got := assistantTexts(result.session); len(got) != 1 || got[0] != final {
				t.Fatalf("assistant history=%q want the joined final once", got)
			}
		})
	}
}

// Text that only resembles the start of a CQ code never forms a token, so it
// renders the same whether it is sent as a text segment or as a string final.
func TestWS_IncompleteCQTextRestatedByPlainFinal(t *testing.T) {
	const text = "The tag starts with [CQ:"
	result := runScriptedTurn(t, scriptedTurn{
		event:        privateEvent(113501, 2501),
		toolCalls:    []core.ToolCall{toolCall("call_i_1", "send_message", map[string]any{"messages": plainChain(text)})},
		finalContent: text,
		wantSends:    2,
	})
	for i, action := range result.sent {
		if _, got := bodyOf(t, action); got != text {
			t.Fatalf("send %d text=%q", i, got)
		}
	}
	if got := assistantTexts(result.session); len(got) != 1 {
		t.Fatalf("assistant history=%q want one entry for the restated final", got)
	}
}

// Native QQ finals with billing on: the receipt rides in the same acknowledged
// message but is not model output, so a final restating the delivery is one
// entry exactly as with billing off.
func TestWS_NativeFinalWithBillingReceiptRestatesDelivery(t *testing.T) {
	for i, billed := range []bool{false, true} {
		t.Run(strconv.FormatBool(billed), func(t *testing.T) {
			alcyone, _ := mockAlcyoneBillingServer(t)
			defer alcyone.Close()
			result := runScriptedTurn(t, scriptedTurn{
				event:        privateEvent(113601+int64(i), 2601+int32(i)),
				toolCalls:    []core.ToolCall{toolCall("call_nb_1", "send_message", map[string]any{"messages": plainChain("done")})},
				finalContent: `{"messages":[{"type":"plain","text":"done","name":"x"}]}`,
				wantSends:    2,
				prepare: func(engine *llm.Engine) {
					if !billed {
						return
					}
					engine.BillingClient = billing.NewClient(alcyone.URL, "test-token", 2*time.Second)
					engine.BillingConfig = billing.Config{
						Enabled: true, BaseURL: alcyone.URL, Timeout: 2 * time.Second,
						MaxOutputTokens: 2048, SafetyMultiplier: 1.2, ModelName: "deepseek-chat",
					}
				},
			})
			_, text := bodyOf(t, result.sent[1])
			if billed != (text != "done") || !strings.HasPrefix(text, "done") {
				t.Fatalf("billed=%v final text=%q", billed, text)
			}
			if got := assistantTexts(result.session); len(got) != 1 {
				t.Fatalf("assistant history=%q want one entry for the restated final", got)
			}
		})
	}
}

func enableBilling(url string) func(*llm.Engine) {
	return func(engine *llm.Engine) {
		engine.BillingClient = billing.NewClient(url, "test-token", 2*time.Second)
		engine.BillingConfig = billing.Config{
			Enabled: true, BaseURL: url, Timeout: 2 * time.Second,
			MaxOutputTokens: 2048, SafetyMultiplier: 1.2, ModelName: "deepseek-chat",
		}
	}
}

// receiptFor learns the receipt text a billed native final appends in this
// harness, by sending a final that cannot collide with it.
func receiptFor(t *testing.T, url string, userID int64) string {
	t.Helper()
	result := runScriptedTurn(t, scriptedTurn{
		event:        privateEvent(userID, int32(userID%1000)),
		toolCalls:    []core.ToolCall{toolCall("call_probe", "send_message", map[string]any{"messages": plainChain("probe")})},
		finalContent: `{"messages":[{"type":"plain","text":"zz","name":"x"}]}`,
		wantSends:    2,
		prepare:      enableBilling(url),
	})
	_, text := bodyOf(t, result.sent[1])
	receipt := strings.TrimPrefix(text, "zz")
	if receipt == text || receipt == "" {
		t.Fatalf("no receipt appended to the final: %q", text)
	}
	return receipt
}

// The appended receipt is identified by where the backend put it, not by its
// text: a model reply that happens to equal the receipt is still model output.
func TestWS_NativeFinalEqualToReceiptTextIsModelOutput(t *testing.T) {
	alcyone, _ := mockAlcyoneBillingServer(t)
	defer alcyone.Close()
	receipt := receiptFor(t, alcyone.URL, 113701)

	t.Run("restated delivery is one entry", func(t *testing.T) {
		result := runScriptedTurn(t, scriptedTurn{
			event:        privateEvent(113702, 2702),
			toolCalls:    []core.ToolCall{toolCall("call_r_1", "send_message", map[string]any{"messages": plainChain(receipt)})},
			finalContent: fmt.Sprintf(`{"messages":[{"type":"plain","text":%q,"name":"x"}]}`, receipt),
			wantSends:    2,
			prepare:      enableBilling(alcyone.URL),
		})
		if _, text := bodyOf(t, result.sent[1]); text != receipt+receipt {
			t.Fatalf("final should carry the model text and the appended receipt, got %q", text)
		}
		if got := assistantTexts(result.session); len(got) != 1 {
			t.Fatalf("assistant history=%q want one entry", got)
		}
	})

	t.Run("acknowledged model text survives a rejected later part", func(t *testing.T) {
		final := fmt.Sprintf(`{"messages":[{"type":"plain","text":%q},{"type":"share","data":{"url":"https://example.invalid/path","title":"Example"}}]}`, receipt)
		muted := map[string]any{"status": "failed", "retcode": 10004, "wording": "muted"}
		result := runScriptedTurn(t, scriptedTurn{
			event:        groupEvent(714000, "开始"),
			toolCalls:    []core.ToolCall{toolCall("call_p_1", "send_message", map[string]any{"messages": plainChain("已发送的回复")})},
			finalContent: final,
			wantSends:    4,
			acks:         map[int]map[string]any{2: muted, 3: muted, 4: muted},
			prepare:      enableBilling(alcyone.URL),
		})
		got := assistantTexts(result.session)
		if len(got) != 2 || got[0] != "已发送的回复" || got[1] != receipt {
			t.Fatalf("assistant history=%q want the delivery and the acknowledged model text", got)
		}
	})
}
