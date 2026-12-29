package onebot

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

const testImageData = "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
const testImageURL = "https://synthetic.invalid/inbound.gif"

func TestOneBotMultimodalFallbackRequest(t *testing.T) {
	image := json.RawMessage(`[{"type":"image","data":{"base64":"` + testImageData + `","url":"` + testImageURL + `"}}]`)
	cqImage, err := json.Marshal(`photo [CQ:image,base64=` + testImageData + `,url=` + testImageURL + `]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		mode              modelrouter.BindingMode
		message           json.RawMessage
		quoted            bool
		unavailable       bool
		withoutCapability bool
		wantGuidance      string
	}{
		{name: "unconfigured", message: image, wantGuidance: parity.NoVisionGuidance},
		{name: "disabled", message: image, mode: modelrouter.BindingDisabled, wantGuidance: parity.NoVisionGuidance},
		{name: "follow dialogue", message: image, mode: modelrouter.BindingFollowDialogue},
		{name: "dedicated vision", message: image, mode: modelrouter.BindingModel},
		{name: "unavailable dedicated vision", message: image, mode: modelrouter.BindingModel, unavailable: true, wantGuidance: parity.VisionRouteUnavailableGuidance},
		{name: "dialogue lacks vision", message: image, mode: modelrouter.BindingFollowDialogue, withoutCapability: true, wantGuidance: parity.VisionRouteUnavailableGuidance},
		{name: "unconfigured CQ", message: cqImage, wantGuidance: parity.NoVisionGuidance},
		{name: "disabled CQ", message: cqImage, mode: modelrouter.BindingDisabled, wantGuidance: parity.NoVisionGuidance},
		{name: "native CQ", message: cqImage, mode: modelrouter.BindingFollowDialogue},
		{name: "dedicated CQ", message: cqImage, mode: modelrouter.BindingModel},
		{name: "disabled quote", message: image, quoted: true, mode: modelrouter.BindingDisabled, wantGuidance: parity.NoVisionGuidance},
		{name: "disabled CQ quote", message: cqImage, quoted: true, mode: modelrouter.BindingDisabled, wantGuidance: parity.NoVisionGuidance},
		{name: "native quote", message: image, quoted: true, mode: modelrouter.BindingFollowDialogue},
		{name: "native CQ quote", message: cqImage, quoted: true, mode: modelrouter.BindingFollowDialogue},
		{name: "dedicated CQ quote", message: cqImage, quoted: true, mode: modelrouter.BindingModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialogue, vision := &mockLLMProvider{}, &mockLLMProvider{responses: []*core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "synthetic image description"}}}}
			engine := newTestEngine(dialogue)
			engine.VisionProvider = vision
			engine.Scope = newTestScopeWithEnv(t, map[string]string{"BOT_NAME": "synthetic-bot", "BOT_ALIASES": ""})
			engine.Models = modeltest.Client(t, newMultimodalTestRouter(t, modelrouter.WorkloadVision, tc.mode, tc.unavailable, func(cfg *modelrouter.Configuration) {
				if tc.withoutCapability {
					cfg.Models[0].Capabilities = []string{"text"}
				}
			}))
			engine.ToolRegistry[tools.InspectMessageImageToolName] = tools.InspectMessageImageTool(engine)
			conn := openMultimodalWS(t, engine)
			event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 2, Message: tc.message}
			if tc.quoted {
				event.Message = json.RawMessage(`"[CQ:reply,id=1] what do you think?"`)
			}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			if tc.quoted {
				answerQuoteLookup(t, conn, event, 1, tc.message)
			}
			ackMultimodalReply(t, conn, "send_private_msg")

			req := singleMultimodalRequest(t, dialogue)
			prompt, parts := dialoguePromptWithoutPayload(t, req, testImageData, testImageURL, "[CQ:image")
			if !strings.Contains(prompt, "[图片]") {
				t.Fatalf("missing image placeholder: %s", prompt)
			}
			if tc.quoted && !strings.Contains(prompt, "<reply_context>") {
				t.Fatalf("missing quote context: %s", prompt)
			}
			if tc.wantGuidance != "" && !strings.Contains(prompt, tc.wantGuidance) {
				t.Fatalf("missing guidance %q: %s", tc.wantGuidance, prompt)
			}
			if tc.wantGuidance == "" && strings.Contains(prompt, "interaction_guidance") {
				t.Fatalf("unexpected route guidance: %s", prompt)
			}
			wantInspection := !tc.unavailable && !tc.withoutCapability && (tc.mode == modelrouter.BindingFollowDialogue || tc.mode == modelrouter.BindingModel)
			if offered := slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == tools.InspectMessageImageToolName }); offered != wantInspection {
				t.Fatalf("inspection offered=%v want=%v", offered, wantInspection)
			}
			wantNative := tc.mode == modelrouter.BindingFollowDialogue && !tc.withoutCapability
			if wantNative {
				assertImagePart(t, parts)
			} else if len(parts) != 0 {
				t.Fatalf("unexpected native parts: %+v", parts)
			}
			const description = "synthetic image description"
			if tc.mode == modelrouter.BindingModel && !tc.unavailable {
				visionRequest := singleMultimodalRequest(t, vision)
				_, preprocessParts := dialoguePromptWithoutPayload(t, visionRequest, testImageData, testImageURL)
				assertImagePart(t, preprocessParts)
				if !strings.Contains(prompt, description) {
					t.Fatalf("missing vision description: %s", prompt)
				}
			} else {
				vision.mu.Lock()
				defer vision.mu.Unlock()
				if len(vision.requests) != 0 || strings.Contains(prompt, description) {
					t.Fatalf("unexpected vision transcription: calls=%d prompt=%s", len(vision.requests), prompt)
				}
			}
		})
	}
}

func TestForwardIngressKeepsTransportPayloadOutOfDialogue(t *testing.T) {
	const forwardID = "synthetic-forward-resource"
	forward := json.RawMessage(`[{"type":"forward","data":{"id":"` + forwardID + `","content":[{"type":"node","data":{"content":[{"type":"image","data":{"file":"base64://` + testImageData + `","url":"` + testImageURL + `"}}]}}]}}]`)
	cqForward := json.RawMessage(`"[CQ:forward,id=` + forwardID + `,url=` + testImageURL + `,file=base64://` + testImageData + `]"`)
	for _, tc := range []struct {
		name    string
		message json.RawMessage
		quote   bool
		buffer  bool
	}{
		{name: "direct", message: forward},
		{name: "quoted", message: forward, quote: true},
		{name: "group buffer", message: forward, buffer: true},
		{name: "CQ", message: cqForward},
		{name: "quoted CQ", message: cqForward, quote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, secret := range []string{forwardID, testImageURL, testImageData} {
				if logged := redactInlineMediaForLog(tc.message); strings.Contains(logged, secret) {
					t.Fatalf("forward attachment data leaked to the transport log: %s", logged)
				}
			}
			dialogue := &mockLLMProvider{}
			engine := newTestEngine(dialogue)
			engine.Scope = newTestScopeWithEnv(t, map[string]string{
				"BOT_NAME": "synthetic-bot", "BOT_ALIASES": "", "ENABLE_PROACTIVE_REPLY": "false", "GROUP_REPLY_ON_MENTION": "true",
			})
			engine.Models = modeltest.Client(t, newMultimodalTestRouter(t, modelrouter.WorkloadVision, modelrouter.BindingFollowDialogue, false))
			conn := openMultimodalWS(t, engine)
			event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 1, Message: tc.message}
			wantAction := "send_private_msg"
			if tc.quote {
				event.MessageID = 2
				event.Message = json.RawMessage(`"[CQ:reply,id=1] what is this forward?"`)
			}
			if tc.buffer {
				event.MessageType, event.GroupID = "group", 13
				wantAction = "send_group_msg"
				if err := conn.WriteJSON(event); err != nil {
					t.Fatal(err)
				}
				event.MessageID = 2
				event.Message = json.RawMessage(`[{"type":"at","data":{"qq":"11"}},{"type":"text","data":{"text":"what is this forward?"}}]`)
			}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			if tc.quote {
				answerQuoteLookup(t, conn, event, 1, tc.message)
			}
			ackMultimodalReply(t, conn, wantAction)
			prompt, parts := dialoguePromptWithoutPayload(t, singleMultimodalRequest(t, dialogue), forwardID, testImageURL, testImageData, "[CQ:forward")
			if len(parts) != 0 || !strings.Contains(prompt, "[forward]") {
				t.Fatalf("expected a forward placeholder with no expanded media: %s, %+v", prompt, parts)
			}
			if tc.buffer && !strings.Contains(prompt, "<recent_group_messages>") {
				t.Fatalf("missing group buffer: %s", prompt)
			}
		})
	}
}

func TestImageInspectionGuidanceUsesGroupTurnCatalog(t *testing.T) {
	for _, proactiveTurn := range []bool{true, false} {
		for _, enabled := range []bool{true, false} {
			name := map[bool]string{true: "proactive", false: "forward_discovery"}[proactiveTurn]
			name += map[bool]string{true: "/enabled", false: "/disabled"}[enabled]
			t.Run(name, func(t *testing.T) {
				captured := make(chan core.ChatRequest, 3)
				dialogue := &mockLLMProvider{}
				dialogue.customChat = func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
					captured <- req
					if proactiveTurn {
						return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "silent", Type: "function", Function: core.ToolCallFunction{Name: llm.StaySilentToolName, Arguments: `{}`}}}}}, nil
					}
					if len(dialogue.requests) == 1 {
						return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "discover", Type: "function", Function: core.ToolCallFunction{Name: qqextend.ToolName, Arguments: `{"action":"discover","capability":"read_forward"}`}}}}}, nil
					}
					return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
				}
				engine := newTestEngine(dialogue)
				engine.VisionProvider = &mockLLMProvider{}
				engine.ToolRegistry[tools.InspectMessageImageToolName] = tools.InspectMessageImageTool(engine)
				engine.ToolRegistry[qqextend.ToolName] = tools.QQTool()
				engine.ToolRegistry[llm.StaySilentToolName] = tools.StaySilentTool()
				engine.Scope = newTestScopeWithEnv(t, map[string]string{
					"PROACTIVE_REPLY_PROBABILITY": "1", "ENABLE_PROACTIVE_REPLY_WHITELIST": "false", "BOT_NAME": "synthetic-bot", "BOT_ALIASES": "",
				})
				router := newMultimodalTestRouter(t, modelrouter.WorkloadVision, modelrouter.BindingModel, false)
				engine.Models = modeltest.Client(t, router)
				if !enabled {
					cfg := router.Active()
					cfg.GroupOverrides = []modelrouter.GroupOverride{{Platform: "onebot", GroupID: "13", Bindings: map[modelrouter.Workload]modelrouter.Binding{
						modelrouter.WorkloadVision: {Mode: modelrouter.BindingDisabled},
					}}}
					if err := router.SaveDraft(cfg); err != nil {
						t.Fatal(err)
					}
					if _, err := router.PublishExpectedRoutes(cfg); err != nil {
						t.Fatal(err)
					}
				}
				conn := openMultimodalWS(t, engine)
				event := model.OneBotEvent{PostType: "message", MessageType: "group", SelfID: 11, UserID: 12, GroupID: 13, MessageID: 1,
					Message: json.RawMessage(`"a new topic"`)}
				if !proactiveTurn {
					event.Message = json.RawMessage(`"[CQ:at,qq=11] how do I open this forward?"`)
				}
				if err := conn.WriteJSON(event); err != nil {
					t.Fatal(err)
				}
				var req core.ChatRequest
				select {
				case req = <-captured:
				case <-time.After(5 * time.Second):
					t.Fatal("no dialogue request")
				}
				if offered := slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == tools.InspectMessageImageToolName }); offered != enabled {
					t.Fatalf("inspection offered=%v want=%v", offered, enabled)
				}
				if !proactiveTurn {
					ackMultimodalReply(t, conn, "send_group_msg")
					select {
					case req = <-captured:
					default:
						t.Fatal("no dialogue request with discovery result")
					}
				}
				var guidance string
				for _, message := range req.Messages {
					if (proactiveTurn && message.Role == core.RoleSystem) || (!proactiveTurn && message.Role == core.RoleTool) {
						text, _ := message.Content.(string)
						guidance += text
					}
				}
				want := "call inspect_message_image"
				if proactiveTurn {
					want = proactive.ImageInspectionGuidance
				} else if !strings.Contains(guidance, "absolute index") {
					t.Fatalf("missing read_forward discovery result: %s", guidance)
				}
				if strings.Contains(guidance, want) != enabled {
					t.Fatalf("inspection guidance must match the turn catalog: enabled=%v guidance=%s", enabled, guidance)
				}
			})
		}
	}
}

func openMultimodalWS(t *testing.T, engine *llm.Engine) *websocket.Conn {
	t.Helper()
	srv, url := startReplyWSTestServer(t, engine)
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func answerQuoteLookup(t *testing.T, conn *websocket.Conn, event model.OneBotEvent, quoteID int64, message json.RawMessage) {
	t.Helper()
	var action model.OneBotAction
	if err := conn.ReadJSON(&action); err != nil {
		t.Fatal(err)
	}
	if action.Action != "get_msg" {
		t.Fatalf("expected get_msg, got %+v", action)
	}
	if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{
		"message_id": quoteID, "message_type": event.MessageType, "user_id": event.UserID, "group_id": event.GroupID, "message": message,
	}}); err != nil {
		t.Fatal(err)
	}
}

func ackMultimodalReply(t *testing.T, conn *websocket.Conn, wantAction string) {
	t.Helper()
	for {
		var action model.OneBotAction
		if err := conn.ReadJSON(&action); err != nil {
			t.Fatal(err)
		}
		if action.Action == "get_group_info" {
			if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"group_id": 13, "group_name": "Test group"}}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if action.Action != wantAction {
			t.Fatalf("expected %s, got %+v", wantAction, action)
		}
		if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 3}}); err != nil {
			t.Fatal(err)
		}
		return
	}
}

func singleMultimodalRequest(t *testing.T, provider *mockLLMProvider) core.ChatRequest {
	t.Helper()
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 {
		t.Fatalf("provider calls=%d want=1", len(provider.requests))
	}
	return provider.requests[0]
}

// Check the whole captured request for transport data after extracting typed
// parts. Callers assert exactly which provider received those parts.
func dialoguePromptWithoutPayload(t *testing.T, req core.ChatRequest, secrets ...string) (string, []core.ContentPart) {
	t.Helper()
	req.Messages = slices.Clone(req.Messages)
	var prompt string
	var parts []core.ContentPart
	for i, message := range req.Messages {
		items, _ := message.Content.([]core.ContentPart)
		if blocks, ok := message.Content.([]any); ok {
			encoded, err := json.Marshal(blocks)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(encoded, &items); err != nil {
				t.Fatal(err)
			}
		}
		if items != nil {
			var text strings.Builder
			for _, item := range items {
				if item.Type == string(core.ContentPartTypeText) {
					text.WriteString(item.Text)
				} else {
					parts = append(parts, item)
				}
			}
			message.Content = text.String()
			req.Messages[i] = message
		}
		if message.Role == core.RoleUser {
			prompt, _ = message.Content.(string)
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(string(body), secret) {
			t.Fatalf("transport data leaked as text: %s", body)
		}
	}
	return prompt, parts
}

func assertImagePart(t *testing.T, parts []core.ContentPart) {
	t.Helper()
	if len(parts) != 1 || parts[0].Type != string(core.ContentPartTypeImage) || parts[0].ImageURL == nil ||
		!strings.HasSuffix(parts[0].ImageURL.URL, ";base64,"+testImageData) {
		t.Fatalf("expected native image bytes, got %+v", parts)
	}
}

func TestAttachmentRouteDistinguishesDisabledBindingFromDisabledDialogue(t *testing.T) {
	ctx := t.Context()
	engine := newTestEngine(&mockLLMProvider{})
	vision := &mockLLMProvider{}
	router := newMultimodalTestRouter(t, modelrouter.WorkloadVision, modelrouter.BindingFollowDialogue, false)
	cfg := router.Active()
	cfg.GroupOverrides = []modelrouter.GroupOverride{
		{Platform: "onebot", GroupID: "41", Bindings: map[modelrouter.Workload]modelrouter.Binding{
			modelrouter.WorkloadVision: {Mode: modelrouter.BindingDisabled},
		}},
		{Platform: "onebot", GroupID: "42", Bindings: map[modelrouter.Workload]modelrouter.Binding{
			modelrouter.WorkloadDialogue: {Mode: modelrouter.BindingDisabled},
		}},
	}
	if err := router.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := router.PublishExpectedRoutes(cfg); err != nil {
		t.Fatal(err)
	}
	snapshot := modeltest.Client(t, router).Snapshot(ctx)
	for _, tc := range []struct{ group, guidance string }{
		{"41", parity.NoVisionGuidance},
		{"42", parity.VisionRouteUnavailableGuidance},
	} {
		scope := modelservice.Scope{Platform: "onebot", GroupID: tc.group}
		mode, _, guidance := attachmentRoute(ctx, engine, snapshot, scope, modelservice.WorkloadVision, vision,
			parity.NoVisionGuidance, parity.VisionRouteUnavailableGuidance)
		if mode != modelservice.BindingDisabled || guidance != tc.guidance {
			t.Errorf("group %s: got mode %q and guidance %q, want disabled and %q", tc.group, mode, guidance, tc.guidance)
		}
	}
}

func newMultimodalTestRouter(t *testing.T, workload modelrouter.Workload, mode modelrouter.BindingMode, unavailable bool, configure ...func(*modelrouter.Configuration)) *modelrouter.Manager {
	t.Helper()
	db, err := storage.OpenWithConfig(t.Context(), t.TempDir(), storage.Config{Backend: storage.SQLite})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const instanceID = "synthetic-instance"
	if _, err := db.SQL.Exec(`INSERT INTO instances (id, name, created_at) VALUES (?, ?, 'now')`, instanceID, instanceID); err != nil {
		t.Fatal(err)
	}
	catalog := modelrouter.NewSQL(db, "")
	cfg := catalog.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://synthetic.invalid/v1", Enabled: true}}
	cfg.Models = []modelrouter.Model{
		{ID: "dialogue", DisplayName: "Dialogue", EndpointID: "endpoint", UpstreamModel: "dialogue", Enabled: true, Capabilities: []string{"text", "vision", "audio", "video"}},
		{ID: "dedicated", DisplayName: "Dedicated", EndpointID: "endpoint", UpstreamModel: "dedicated", Enabled: true},
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	if err := catalog.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	routes := modelrouter.NewSQL(db, instanceID)
	cfg = routes.Active()
	cfg.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "dialogue"}
	if mode == "" {
		delete(cfg.GlobalBindings, workload)
	} else {
		cfg.GlobalBindings[workload] = modelrouter.Binding{Mode: mode}
		if mode == modelrouter.BindingModel {
			cfg.GlobalBindings[workload] = modelrouter.Binding{Mode: mode, ModelID: "dedicated"}
		}
	}
	if err := routes.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.PublishExpectedRoutes(cfg); err != nil {
		t.Fatal(err)
	}
	if unavailable {
		cfg = catalog.Active()
		cfg.Models[1].Enabled = false
		if err := catalog.SaveDraft(cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := catalog.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	return routes
}
