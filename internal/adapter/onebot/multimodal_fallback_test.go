package onebot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

func TestOneBotMultimodalFallbackRequest(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         modelrouter.BindingMode
		unavailable  bool
		wantVision   bool
		wantGuidance string
	}{
		{name: "unconfigured with vision-capable dialogue", wantGuidance: parity.NoVisionGuidance},
		{name: "disabled with vision-capable dialogue", mode: modelrouter.BindingDisabled, wantGuidance: parity.NoVisionGuidance},
		{name: "follow dialogue", mode: modelrouter.BindingFollowDialogue, wantVision: true},
		{name: "dedicated vision", mode: modelrouter.BindingModel, wantVision: true},
		{name: "unavailable dedicated vision", mode: modelrouter.BindingModel, unavailable: true, wantGuidance: parity.VisionRouteUnavailableGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialogue, vision := &mockLLMProvider{}, &mockLLMProvider{responses: []*core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "synthetic image description"}}}}
			engine := newTestEngine(dialogue)
			engine.VisionProvider = vision
			engine.Scope = newTestScopeWithEnv(t, map[string]string{"BOT_NAME": "synthetic-bot", "BOT_ALIASES": ""})
			engine.ModelRouter = newMultimodalTestRouter(t, modelrouter.WorkloadVision, tc.mode, tc.unavailable)
			engine.ToolRegistry[tools.InspectMessageImageToolName] = tools.InspectMessageImageTool(engine)
			srv, url := startReplyWSTestServer(t, engine)
			defer srv.Close()
			conn, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			// Short numeric IDs are synthetic transport fixtures.
			event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 1, Message: json.RawMessage(`[{"type":"image","data":{"file":"base64://R0lGODlh"}}]`)}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			var action model.OneBotAction
			if err := conn.ReadJSON(&action); err != nil {
				t.Fatal(err)
			}
			if action.Action != "send_private_msg" {
				t.Fatalf("unexpected action: %+v", action)
			}
			if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 2}}); err != nil {
				t.Fatal(err)
			}
			dialogue.mu.Lock()
			defer dialogue.mu.Unlock()
			if len(dialogue.requests) != 1 {
				t.Fatalf("dialogue calls=%d", len(dialogue.requests))
			}
			messages := dialogue.requests[0].Messages
			last := messages[len(messages)-1].Content
			prompt, ok := last.(string)
			if !ok {
				t.Fatalf("dialogue request inlined an image: %+v", last)
			}
			if !strings.Contains(prompt, "[图片]") || strings.Contains(prompt, "base64,") {
				t.Fatalf("incorrect image placeholder: %s", prompt)
			}
			if tc.wantGuidance != "" && !strings.Contains(prompt, tc.wantGuidance) {
				t.Fatalf("missing guidance %q: %s", tc.wantGuidance, prompt)
			}
			if tc.wantGuidance == "" && strings.Contains(prompt, "interaction_guidance") {
				t.Fatalf("unexpected route guidance: %s", prompt)
			}
			var inspectOffered bool
			for _, tool := range dialogue.requests[0].Tools {
				inspectOffered = inspectOffered || tool.Name == tools.InspectMessageImageToolName
			}
			if inspectOffered != tc.wantVision {
				t.Fatalf("inspection offered=%v want=%v", inspectOffered, tc.wantVision)
			}
			vision.mu.Lock()
			defer vision.mu.Unlock()
			if tc.wantVision {
				if len(vision.requests) != 1 || !strings.Contains(prompt, "synthetic image description") {
					t.Fatalf("expected a separate vision request and description: calls=%d prompt=%s", len(vision.requests), prompt)
				}
				visionMessages, err := json.Marshal(vision.requests[0].Messages)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(visionMessages), "base64,R0lGODlh") {
					t.Fatalf("vision request lost the image: %s", visionMessages)
				}
			} else if len(vision.requests) != 0 {
				t.Fatalf("vision calls=%d want=0", len(vision.requests))
			}
		})
	}
}

func newMultimodalTestRouter(t *testing.T, workload modelrouter.Workload, mode modelrouter.BindingMode, unavailable bool) *modelrouter.Manager {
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
