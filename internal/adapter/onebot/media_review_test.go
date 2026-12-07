package onebot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/gorilla/websocket"
)

func TestQuotedMediaRequiresTranscriptionRoute(t *testing.T) {
	wav := base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt synthetic-quoted-voice"))
	for _, tc := range []struct {
		name         string
		recordRef    string // empty: inline wav
		mode         modelrouter.BindingMode
		wantGuidance string
		wantCall     bool
	}{
		{name: "unconfigured quote", wantGuidance: parity.NoMediaGuidance},
		{name: "disabled quote is not fetched", recordRef: "synthetic-voice.amr", mode: modelrouter.BindingDisabled, wantGuidance: parity.NoMediaGuidance},
		{name: "configured quote is transcribed", mode: modelrouter.BindingFollowDialogue, wantCall: true},
		{name: "unreadable configured quote", recordRef: "synthetic-voice.amr", mode: modelrouter.BindingFollowDialogue, wantGuidance: parity.MediaUnavailableGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialogue := &mockLLMProvider{}
			engine := newTestEngine(dialogue)
			engine.Security = security.NewController(t.TempDir())
			engine.Security.SetMode(security.ControlModeAggressive)
			engine.Security.SetClassifier(&stubSecurityClassifier{})
			media := &mockLLMProvider{responses: []*core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "synthetic quoted transcription"}}}}
			engine.MediaProvider = media
			engine.ModelRouter = newMultimodalTestRouter(t, modelrouter.WorkloadMedia, tc.mode, false)
			recordFile := "base64://" + wav
			if tc.recordRef != "" {
				recordFile = tc.recordRef
			}
			srv, url := startReplyWSTestServer(t, engine)
			defer srv.Close()
			conn, _, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			// Short numeric IDs are synthetic transport fixtures.
			event := model.OneBotEvent{SelfID: 200, PostType: "message", MessageType: "private", UserID: 101, MessageID: 45,
				Message: json.RawMessage(`[{"type":"reply","data":{"id":"44"}},{"type":"text","data":{"text":"你觉得呢？"}}]`)}
			if err := conn.WriteJSON(event); err != nil {
				t.Fatal(err)
			}
			for {
				var action model.OneBotAction
				if err := conn.ReadJSON(&action); err != nil {
					t.Fatal(err)
				}
				if action.Action == "send_private_msg" {
					_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{"message_id": 46}})
					break
				}
				if action.Action == "get_record" {
					if tc.mode != modelrouter.BindingFollowDialogue {
						t.Fatal("disabled route attempted to fetch quoted media")
					}
					_ = conn.WriteJSON(map[string]any{"status": "failed", "retcode": 1200, "echo": action.Echo})
					continue
				}
				if action.Action != "get_msg" {
					t.Fatalf("unexpected action: %s", action.Action)
				}
				_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]any{
					"message_id": 44, "message_type": "private", "user_id": event.UserID,
					"message": []map[string]any{
						{"type": "text", "data": map[string]any{"text": "听听这个"}},
						{"type": "record", "data": map[string]any{"file": recordFile}},
					},
				}})
			}
			dialogue.mu.Lock()
			defer dialogue.mu.Unlock()
			if len(dialogue.requests) != 1 {
				t.Fatalf("dialogue calls=%d", len(dialogue.requests))
			}
			messages := dialogue.requests[0].Messages
			prompt, ok := messages[len(messages)-1].Content.(string)
			if !ok || strings.Contains(prompt, wav) {
				t.Fatalf("dialogue request inlined quoted audio: %+v", messages[len(messages)-1].Content)
			}
			if !strings.Contains(prompt, "[语音]") {
				t.Fatalf("missing quoted media placeholder: %s", prompt)
			}
			if tc.wantGuidance != "" && !strings.Contains(prompt, tc.wantGuidance) {
				t.Fatalf("missing guidance %q: %s", tc.wantGuidance, prompt)
			}
			media.mu.Lock()
			defer media.mu.Unlock()
			if tc.wantCall {
				if len(media.requests) != 1 || !strings.Contains(prompt, "synthetic quoted transcription") {
					t.Fatalf("expected a separate media request and transcription: calls=%d prompt=%s", len(media.requests), prompt)
				}
			} else if len(media.requests) != 0 {
				t.Fatalf("media calls=%d want=0", len(media.requests))
			}
		})
	}
}

func TestRedactInlineMediaForLog(t *testing.T) {
	payload := base64.StdEncoding.EncodeToString([]byte("synthetic-inline-audio-bytes"))
	raw := json.RawMessage(`[{"type":"text","data":{"text":"听"}},{"type":"record","data":{"file":"base64://` + payload + `","file_size":"28"}},{"type":"file","data":{"name":"clip.mp4","base64":"` + payload + `"}},{"type":"image","data":{"file":"base64://R0lGODlh"}}]`)
	logged := redactInlineMediaForLog(raw)
	if strings.Contains(logged, payload) {
		t.Fatalf("inline media leaked into log: %s", logged)
	}
	if !strings.Contains(logged, "[audio omitted: encoded_size=") || !strings.Contains(logged, "[video omitted: encoded_size=") {
		t.Fatalf("missing media placeholders: %s", logged)
	}
	if !strings.Contains(logged, `"text":"听"`) || !strings.Contains(logged, "base64://R0lGODlh") || !strings.Contains(logged, `"file_size":"28"`) {
		t.Fatalf("non-media content changed: %s", logged)
	}
	plain := json.RawMessage(`[{"type":"record","data":{"file":"voice.amr","url":"https://multimedia.nt.qq.com.cn/x"}}]`)
	if got := redactInlineMediaForLog(plain); got != string(plain) {
		t.Fatalf("message without inline media must be logged verbatim: %s", got)
	}
}

// Audio and video files reach models through transcription or native input
// only; the attachment path must not download them into the sandbox.
func TestInboundMediaFilesAreNotImportedIntoSandbox(t *testing.T) {
	data := []byte("ID3\x04\x00synthetic-song")
	c, backend, count := fileTestConnection(t, data)
	media := fileEvent(101, 11, "song.MP3", int64(len(data)))
	session := c.engine.SessionManager.GetOrCreate(c.historyKey(media))
	c.rememberInboundFiles(media)
	if _, infos := listTurn(t, c, media, session); len(infos) != 0 {
		t.Fatalf("media file was offered as a sandbox attachment: %+v", infos)
	}
	document := fileEvent(102, 11, "notes.docx", int64(len(data)))
	c.rememberInboundFiles(document)
	turn, infos := listTurn(t, c, document, session)
	if len(infos) != 1 || infos[0].Name != "notes.docx" || infos[0].Status != "available" {
		t.Fatalf("ordinary attachment changed: %+v", infos)
	}
	if count.Load() != 0 {
		t.Fatalf("listing downloaded %d files", count.Load())
	}
	if result := turn.importFile(context.Background(), infos[0].Ref); result.Error != "" {
		t.Fatalf("document import failed: %+v", result)
	}
	if count.Load() != 1 {
		t.Fatalf("downloads=%d, want only the document", count.Load())
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	for name := range backend.files {
		if strings.Contains(name, "song") {
			t.Fatalf("media file written to sandbox: %s", name)
		}
	}
}
