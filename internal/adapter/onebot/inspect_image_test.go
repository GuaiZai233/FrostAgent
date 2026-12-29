package onebot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/tools"

	"github.com/gorilla/websocket"
)

func TestLoadObservedImageResolvesCurrentMessageAndQuotedAncestors(t *testing.T) {
	currentImage := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x01}
	quotedImage := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	ancestorImage := []byte("GIF89a ancestor")

	conn := newWSConnection(nil)
	event := model.OneBotEvent{MessageType: "group", GroupID: 42, UserID: 10001, MessageID: 500}
	currentSegments := []content.MessageSegment{
		{Type: "text", Data: map[string]any{"text": "看看这张"}},
		{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(currentImage)}},
	}
	reply := resolvedReplyContext{
		MessageID: "400",
		SessionID: "group:42",
		Segments: []content.MessageSegment{
			{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(quotedImage)}},
		},
		Ancestors: []resolvedReplyContext{{
			MessageID: "300",
			SessionID: "group:42",
			Segments: []content.MessageSegment{
				{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(ancestorImage)}},
			},
		}},
	}

	for _, tc := range []struct {
		name string
		id   string
		want []byte
	}{
		{"current message", "500", currentImage},
		{"quoted message", "400", quotedImage},
		{"quoted ancestor", "300", ancestorImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := conn.loadObservedImage(context.Background(), event, reply, currentSegments, tc.id, 0)
			if err != nil {
				t.Fatalf("load image: %v", err)
			}
			if string(data) != string(tc.want) {
				t.Fatalf("loaded bytes = %q, want %q", data, tc.want)
			}
		})
	}
}

func TestLoadObservedImageSelectsImageIndexAndRejectsUnusableIDs(t *testing.T) {
	first := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x01}
	second := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	conn := newWSConnection(nil)
	event := model.OneBotEvent{MessageType: "group", GroupID: 42, UserID: 10001, MessageID: 500}
	currentSegments := []content.MessageSegment{
		{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(first)}},
		{Type: "text", Data: map[string]any{"text": "not an image"}},
		{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(second)}},
	}

	data, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, currentSegments, "500", 1)
	if err != nil {
		t.Fatalf("load second image: %v", err)
	}
	if string(data) != string(second) {
		t.Fatalf("image index 1 loaded %q, want %q", data, second)
	}

	if _, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, currentSegments, "500", 2); err == nil {
		t.Fatal("expected out-of-range image index error")
	}

	// Historical IDs must be numeric before the adapter can ask the platform.
	if _, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, currentSegments, "msg_abc", 0); err == nil ||
		!strings.Contains(err.Error(), "不是数字") {
		t.Fatalf("unexpected non-numeric message_id error: %v", err)
	}
	if _, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, currentSegments, "", 0); err == nil {
		t.Fatal("expected empty message_id error")
	}
}

func TestLoadObservedImageCountsUnreadableImageSlots(t *testing.T) {
	readable := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x01}
	conn := newWSConnection(nil)
	event := model.OneBotEvent{MessageType: "group", GroupID: 42, UserID: 10001, MessageID: 500}
	segments := []content.MessageSegment{
		// The first model-visible [图片] has no readable source; it must still
		// occupy index 0 instead of shifting the second image into its place.
		{Type: "image", Data: map[string]any{}},
		{Type: "image", Data: map[string]any{"base64": base64.StdEncoding.EncodeToString(readable)}},
	}

	if _, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, segments, "500", 0); err == nil ||
		!strings.Contains(err.Error(), "no readable source") {
		t.Fatalf("unexpected unreadable image index error: %v", err)
	}

	data, err := conn.loadObservedImage(context.Background(), event, resolvedReplyContext{}, segments, "500", 1)
	if err != nil {
		t.Fatalf("load second image: %v", err)
	}
	if string(data) != string(readable) {
		t.Fatalf("image index 1 loaded %q, want %q", data, readable)
	}
}

func TestWSInspectMessageImageUsesGetMsgAndVision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        modelrouter.BindingMode
		unavailable bool
		wantResult  string
	}{
		{name: "dedicated vision", mode: modelrouter.BindingModel, wantResult: "历史消息里的图片是一张海报"},
		{name: "follow dialogue", mode: modelrouter.BindingFollowDialogue, wantResult: "历史消息里的图片是一张海报"},
		{name: "disabled", mode: modelrouter.BindingDisabled, wantResult: "视觉能力已禁用"},
		{name: "unavailable dedicated vision", mode: modelrouter.BindingModel, unavailable: true, wantResult: "图片识别模型不可用"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testWSInspectMessageImage(t, tc.mode, tc.unavailable, tc.wantResult)
		})
	}
}

func testWSInspectMessageImage(t *testing.T, mode modelrouter.BindingMode, unavailable bool, wantResult string) {
	t.Helper()
	wantVision := mode != modelrouter.BindingDisabled && !unavailable
	imageBytes := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x03}
	visionProvider := &mockLLMProvider{responses: []*core.ChatResponse{{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: "历史消息里的图片是一张海报。"},
	}}}
	dialogueProvider := &mockLLMProvider{responses: []*core.ChatResponse{
		{
			Message: core.ChatMessage{
				Role: core.RoleAssistant,
				ToolCalls: []core.ToolCall{{
					ID:   "call-inspect-image",
					Type: "function",
					Function: core.ToolCallFunction{
						Name:      tools.InspectMessageImageToolName,
						Arguments: `{"message_id":"42","image_index":0}`,
					},
				}},
			},
		},
		{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "我看过那张海报了"}},
	}}
	engine := newTestEngine(dialogueProvider)
	engine.VisionProvider = visionProvider
	engine.Models = modeltest.Client(t, newMultimodalTestRouter(t, modelrouter.WorkloadVision, mode, unavailable))
	engine.ToolRegistry[tools.InspectMessageImageToolName] = tools.InspectMessageImageTool(engine)

	srv, wsURL := startReplyWSTestServer(t, engine)
	defer srv.Close()

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("connect test websocket: %v", err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	event := model.OneBotEvent{
		SelfID:      20001,
		PostType:    "message",
		MessageType: "private",
		UserID:      10001,
		MessageID:   100,
		Message:     json.RawMessage(`[{"type":"text","data":{"text":"刚才那张图是什么"}}]`),
	}
	eventBytes, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, eventBytes); err != nil {
		t.Fatalf("send event: %v", err)
	}

	var replyAction model.OneBotAction
	if err := conn.ReadJSON(&replyAction); err != nil {
		t.Fatalf("read first action: %v", err)
	}
	if wantVision {
		if replyAction.Action != "get_msg" {
			t.Fatalf("first action = %q, want get_msg", replyAction.Action)
		}
		lookupResponse := map[string]any{
			"status":  "ok",
			"retcode": 0,
			"echo":    replyAction.Echo,
			"data": map[string]any{
				"message_id":   42,
				"message_type": "private",
				"user_id":      event.UserID,
				"message": []map[string]any{{
					"type": "image",
					"data": map[string]any{"base64": base64.StdEncoding.EncodeToString(imageBytes)},
				}},
			},
		}
		if err := conn.WriteJSON(lookupResponse); err != nil {
			t.Fatalf("send get_msg response: %v", err)
		}
		if err := conn.ReadJSON(&replyAction); err != nil {
			t.Fatalf("read final reply: %v", err)
		}
	}
	if replyAction.Action != "send_private_msg" {
		t.Fatalf("final action = %q, want send_private_msg", replyAction.Action)
	}

	ack, _ := json.Marshal(map[string]any{"status": "ok", "retcode": 0, "echo": replyAction.Echo})
	if err := conn.WriteMessage(websocket.TextMessage, ack); err != nil {
		t.Fatalf("send final ack: %v", err)
	}

	if dialogueProvider.reqCount != 2 {
		t.Fatalf("dialogue provider calls = %d, want 2", dialogueProvider.reqCount)
	}
	if wantVision {
		if visionProvider.reqCount != 1 {
			t.Fatalf("vision provider calls = %d, want 1", visionProvider.reqCount)
		}
		imageRequest, err := json.Marshal(visionProvider.requests[0].Messages)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(imageRequest), "data:image/png;base64,"+base64.StdEncoding.EncodeToString(imageBytes)) {
			t.Fatalf("image description request lost image bytes: %s", imageRequest)
		}
	} else if visionProvider.reqCount != 0 {
		t.Fatalf("vision provider calls = %d, want 0", visionProvider.reqCount)
	}
	secondRequest, err := json.Marshal(dialogueProvider.requests[1].Messages)
	if err != nil {
		t.Fatalf("marshal second dialogue request: %v", err)
	}
	if !strings.Contains(string(secondRequest), wantResult) || strings.Contains(string(secondRequest), base64.StdEncoding.EncodeToString(imageBytes)) {
		t.Fatalf("expected textual tool result %q in dialogue request: %s", wantResult, secondRequest)
	}
}
