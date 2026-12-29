package onebot

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
)

func TestOneBotMediaRouting(t *testing.T) {
	wav := base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt synthetic-voice"))
	mp3 := base64.StdEncoding.EncodeToString([]byte("ID3\x04\x00synthetic-transcoded-voice"))
	// A complete ISO BMFF file-type box recognized by the video loader.
	mp4 := base64.StdEncoding.EncodeToString([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42"))
	const sourceURL = "https://synthetic.invalid/inbound-media"
	inlineVoice := `[{"type":"record","data":{"file":"base64://` + wav + `","url":"` + sourceURL + `"}}]`
	inlineVideo := `[{"type":"video","data":{"file":"base64://` + mp4 + `","url":"` + sourceURL + `"}}]`
	remoteVoice := `[{"type":"record","data":{"file":"synthetic-voice.amr","url":"` + sourceURL + `"}}]`
	for _, tc := range []struct {
		name         string
		message      string
		mode         modelrouter.BindingMode
		unavailable  bool
		format       api.Format
		withoutVideo bool
		getRecord    map[string]any // nil: the action fails
		mediaFormat  string
		payload      string
		wantGuidance string
	}{
		{name: "unconfigured with audio-capable dialogue", message: inlineVoice, payload: wav, wantGuidance: parity.NoMediaGuidance},
		{name: "disabled with video-capable dialogue", mode: modelrouter.BindingDisabled, message: inlineVideo, payload: mp4, wantGuidance: parity.NoMediaGuidance},
		{name: "native audio", message: inlineVoice, mode: modelrouter.BindingFollowDialogue, mediaFormat: "wav", payload: wav},
		{name: "native video", message: inlineVideo, mode: modelrouter.BindingFollowDialogue, mediaFormat: "mp4", payload: mp4},
		{name: "dedicated audio", message: inlineVoice, mode: modelrouter.BindingModel, mediaFormat: "wav", payload: wav},
		{name: "dedicated video", message: inlineVideo, mode: modelrouter.BindingModel, mediaFormat: "mp4", payload: mp4},
		{name: "unsupported native video capability", message: inlineVideo, mode: modelrouter.BindingFollowDialogue, withoutVideo: true, payload: mp4, wantGuidance: "主对话模型或接口不支持当前消息的第 1 个附件（视频）"},
		{name: "unsupported native audio API", message: inlineVoice, mode: modelrouter.BindingFollowDialogue, format: api.Anthropic, payload: wav, wantGuidance: "主对话模型或接口不支持当前消息的第 1 个附件（音频）"},
		{name: "unavailable dedicated media", message: inlineVoice, mode: modelrouter.BindingModel, unavailable: true, payload: wav, wantGuidance: parity.MediaRouteUnavailableGuidance},
		{name: "transcoded record", message: remoteVoice, mode: modelrouter.BindingModel, getRecord: map[string]any{"base64": mp3, "file": "/synthetic/onebot/voice.mp3"}, mediaFormat: "mp3", payload: mp3},
		{name: "unreadable record", message: remoteVoice, mode: modelrouter.BindingModel, wantGuidance: parity.MediaUnavailableGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialogue := &mockLLMProvider{}
			media := &mockLLMProvider{responses: []*core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "说话内容：synthetic transcription"}}}}
			engine := newTestEngine(dialogue)
			engine.MediaProvider = media
			engine.Scope = newTestScopeWithEnv(t, map[string]string{"BOT_NAME": "synthetic-bot", "BOT_ALIASES": ""})
			engine.Models = modeltest.Client(t, newMultimodalTestRouter(t, modelrouter.WorkloadMedia, tc.mode, tc.unavailable, func(cfg *modelrouter.Configuration) {
				if tc.withoutVideo {
					cfg.Models[0].Capabilities = []string{"text", "audio"}
				}
				cfg.Endpoints[0].APIFormat = string(tc.format)
			}))
			conn := openMultimodalWS(t, engine)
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

			req := singleMultimodalRequest(t, dialogue)
			prompt, nativeParts := dialoguePromptWithoutPayload(t, req, tc.payload, sourceURL, "synthetic-voice.amr")
			if !strings.Contains(prompt, "[语音]") && !strings.Contains(prompt, "[视频]") {
				t.Fatalf("media placeholder missing: %s", prompt)
			}
			if tc.wantGuidance != "" && !strings.Contains(prompt, tc.wantGuidance) {
				t.Fatalf("guidance %q missing: %s", tc.wantGuidance, prompt)
			}
			if tc.wantGuidance == "" && strings.Contains(prompt, "media_guidance") {
				t.Fatalf("unexpected media guidance: %s", prompt)
			}

			if tc.mediaFormat != "" && tc.mode == modelrouter.BindingFollowDialogue {
				assertMediaPart(t, nativeParts, tc.mediaFormat, tc.payload)
			} else if len(nativeParts) != 0 {
				t.Fatalf("unexpected native media parts: %+v", nativeParts)
			}
			const transcription = llm.MediaResultLabel + "说话内容：synthetic transcription"
			if tc.mode == modelrouter.BindingModel && tc.mediaFormat != "" {
				preprocessed := singleMultimodalRequest(t, media)
				if preprocessed.UsageModule != "vision" {
					t.Fatalf("media usage module=%q, want vision", preprocessed.UsageModule)
				}
				_, parts := dialoguePromptWithoutPayload(t, preprocessed, tc.payload, sourceURL)
				assertMediaPart(t, parts, tc.mediaFormat, tc.payload)
				if !strings.Contains(prompt, transcription) {
					t.Fatalf("transcription missing from dialogue prompt: %s", prompt)
				}
			} else {
				media.mu.Lock()
				defer media.mu.Unlock()
				if len(media.requests) != 0 || strings.Contains(prompt, transcription) {
					t.Fatalf("unexpected media transcription: calls=%d prompt=%s", len(media.requests), prompt)
				}
			}

			sessCore, ok := engine.SessionManager.Get(historyKey(event))
			if !ok {
				t.Fatal("session missing")
			}
			sess := sessCore.(*llm.SessionContext)
			if stored, _ := sess.LastActualRequest(); tc.payload != "" && strings.Contains(stored, tc.payload) {
				t.Fatalf("checkpointed request kept audio bytes: %s", stored)
			}
			// The reply goroutine may still be committing history after the
			// send ACK, so read it through the locked snapshot.
			for _, history := range sess.Snapshot() {
				if text, _ := history.Content.(string); tc.payload != "" && strings.Contains(text, tc.payload) {
					t.Fatalf("history kept audio bytes: %s", text)
				}
			}
		})
	}
}

func assertMediaPart(t *testing.T, parts []core.ContentPart, format, payload string) {
	t.Helper()
	if len(parts) != 1 {
		t.Fatalf("got %d media parts, want one", len(parts))
	}
	part := parts[0]
	if format == "mp4" {
		if part.Type != string(core.ContentPartTypeVideo) || part.VideoURL == nil || part.VideoURL.URL != "data:video/mp4;base64,"+payload {
			t.Fatalf("incorrect video part: %+v", part)
		}
	} else if part.Type != string(core.ContentPartTypeAudio) || part.InputAudio == nil || part.InputAudio.Format != format || part.InputAudio.Data != payload {
		t.Fatalf("incorrect audio part: %+v", part)
	}
}
