package onebot

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/gorilla/websocket"
)

func TestOneBotMediaRouting(t *testing.T) {
	wav := base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt synthetic-voice"))
	mp3 := base64.StdEncoding.EncodeToString([]byte("ID3\x04\x00synthetic-transcoded-voice"))
	inlineVoice := `[{"type":"record","data":{"file":"base64://` + wav + `"}}]`
	remoteVoice := `[{"type":"record","data":{"file":"synthetic-voice.amr"}}]`
	for _, tc := range []struct {
		name         string
		message      string
		mode         modelrouter.BindingMode
		unavailable  bool
		getRecord    map[string]any // nil: the action fails
		wantFormat   string         // input_audio format seen by the consuming model
		wantData     string
		wantGuidance string
	}{
		{name: "unconfigured with audio-capable dialogue", message: inlineVoice, wantGuidance: parity.NoMediaGuidance},
		{name: "disabled with video-capable dialogue", mode: modelrouter.BindingDisabled, message: `[{"type":"video","data":{"file":"base64://` + wav + `"}}]`, wantGuidance: parity.NoMediaGuidance},
		{name: "follow dialogue", message: inlineVoice, mode: modelrouter.BindingFollowDialogue, wantFormat: "wav", wantData: wav},
		{name: "dedicated media", message: inlineVoice, mode: modelrouter.BindingModel, wantFormat: "wav", wantData: wav},
		{name: "unavailable dedicated media", message: inlineVoice, mode: modelrouter.BindingModel, unavailable: true, wantGuidance: parity.MediaRouteUnavailableGuidance},
		{name: "transcoded record", message: remoteVoice, mode: modelrouter.BindingModel, getRecord: map[string]any{"base64": mp3, "file": "/synthetic/onebot/voice.mp3"}, wantFormat: "mp3", wantData: mp3},
		{name: "unreadable record", message: remoteVoice, mode: modelrouter.BindingModel, wantGuidance: parity.MediaUnavailableGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialogue := &mockLLMProvider{}
			media := &mockLLMProvider{responses: []*core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "说话内容：synthetic transcription"}}}}
			engine := newTestEngine(dialogue)
			engine.MediaProvider = media
			engine.Scope = newTestScopeWithEnv(t, map[string]string{"BOT_NAME": "synthetic-bot", "BOT_ALIASES": ""})
			engine.ModelRouter = newMultimodalTestRouter(t, modelrouter.WorkloadMedia, tc.mode, tc.unavailable)
			srv, url := startReplyWSTestServer(t, engine)
			defer srv.Close()
			conn, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			// Short numeric IDs are synthetic transport fixtures.
			event := model.OneBotEvent{PostType: "message", MessageType: "private", SelfID: 11, UserID: 12, MessageID: 1, Message: json.RawMessage(tc.message)}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			for {
				var action model.OneBotAction
				if err := conn.ReadJSON(&action); err != nil {
					t.Fatal(err)
				}
				if action.Action == "send_private_msg" {
					_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 2}})
					break
				}
				if action.Action != "get_record" {
					t.Fatalf("unexpected action: %+v", action)
				}
				params := action.Params.(map[string]any)
				if params["out_format"] != "mp3" || params["file"] != "synthetic-voice.amr" {
					t.Fatalf("unexpected get_record params: %+v", params)
				}
				if tc.getRecord == nil {
					_ = conn.WriteJSON(map[string]any{"status": "failed", "retcode": 100, "echo": action.Echo, "data": nil})
					continue
				}
				_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": tc.getRecord})
			}

			dialogue.mu.Lock()
			defer dialogue.mu.Unlock()
			media.mu.Lock()
			defer media.mu.Unlock()
			if len(dialogue.requests) != 1 {
				t.Fatalf("dialogue calls=%d", len(dialogue.requests))
			}
			messages := dialogue.requests[0].Messages
			last := messages[len(messages)-1].Content
			prompt, ok := last.(string)
			if !ok {
				t.Fatalf("dialogue request inlined media: %+v", last)
			}
			if !strings.Contains(prompt, "[语音]") && !strings.Contains(prompt, "[视频]") {
				t.Fatalf("media placeholder missing: %s", prompt)
			}
			if tc.wantGuidance != "" && !strings.Contains(prompt, tc.wantGuidance) {
				t.Fatalf("guidance %q missing: %s", tc.wantGuidance, prompt)
			}
			if tc.wantGuidance == "" && strings.Contains(prompt, "media_guidance") {
				t.Fatalf("unexpected media guidance: %s", prompt)
			}

			wantMediaCalls := 0
			if tc.wantFormat != "" {
				if len(media.requests) != 1 {
					t.Fatalf("media calls=%d want=1", len(media.requests))
				}
				wantMediaCalls = 1
				if media.requests[0].UsageModule != "vision" {
					t.Fatalf("media usage module=%q, want the rollback-safe vision module", media.requests[0].UsageModule)
				}
				request := media.requests[0].Messages[len(media.requests[0].Messages)-1].Content.([]core.ContentPart)
				if len(request) != 2 || request[1].InputAudio == nil || request[1].InputAudio.Format != tc.wantFormat || request[1].InputAudio.Data != tc.wantData {
					t.Fatalf("media model got wrong payload: %+v", request)
				}
				if !strings.Contains(prompt, llm.MediaResultLabel+"说话内容：synthetic transcription") {
					t.Fatalf("transcription missing from dialogue prompt: %s", prompt)
				}
			}
			if len(media.requests) != wantMediaCalls {
				t.Fatalf("media calls=%d want=%d", len(media.requests), wantMediaCalls)
			}

			sessCore, ok := engine.SessionManager.Get(historyKey(event))
			if !ok {
				t.Fatal("session missing")
			}
			sess := sessCore.(*llm.SessionContext)
			if stored, _ := sess.LastActualRequest(); tc.wantData != "" && strings.Contains(stored, tc.wantData) {
				t.Fatalf("checkpointed request kept audio bytes: %s", stored)
			}
			// The reply goroutine may still be committing history after the
			// send ACK, so read it through the locked snapshot.
			for _, history := range sess.Snapshot() {
				if text, _ := history.Content.(string); tc.wantData != "" && strings.Contains(text, tc.wantData) {
					t.Fatalf("history kept audio bytes: %s", text)
				}
			}
		})
	}
}
