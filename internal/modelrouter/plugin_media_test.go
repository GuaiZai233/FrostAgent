package modelrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestModelServiceMediaRedaction(t *testing.T) {
	const audio, video = "c3ludGhldGljLWF1ZGlv", "c3ludGhldGljLXZpZGVv"
	parts := []core.ContentPart{
		{Type: "input_audio", InputAudio: &core.InputAudio{Format: "mp3", Data: audio}},
		{Type: "video_url", VideoURL: &core.VideoURL{URL: "data:video/mp4;base64," + video}},
	}
	raw, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	var generic []any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), audio) || !strings.Contains(string(body), video) {
			t.Error("upstream did not receive the original media")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	log := logs.New("instance-a", "synthetic", 100)
	scope := runtimescope.New(nil, nil, log)
	defer scope.Cancel()
	_, client := registerModel(t, seedStreamingModel(t, server), nil, scope)
	p := client.Provider(WorkloadDialogue, time.Second)
	for _, content := range []any{parts, generic, json.RawMessage(raw)} {
		req := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: content}}}
		if _, err := p.Chat(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Stream(t.Context(), req, func(context.Context, string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(req.Messages[0].Content, content) {
			t.Fatal("modified caller's messages")
		}
	}
	logged := 0
	for _, entry := range log.Snapshot() {
		if strings.Contains(entry.Content, audio) || strings.Contains(entry.Content, video) {
			t.Error("inline bytes in logs")
		}
		if entry.Category == logs.LLM_REQUEST {
			logged++
			if !strings.Contains(entry.Content, "[audio omitted:") || !strings.Contains(entry.Content, "[video omitted:") {
				t.Error("missing media placeholders")
			}
		}
	}
	for _, bad := range []string{`{"input_audio":{"data":"unexpected"}}`, `[{"type":"audio","unhandled":"unexpected"}]`, `[{"type":"input_audio","input_audio":"bad"}]`} {
		out, err := p.Chat(t.Context(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: json.RawMessage(bad)}}})
		if out != nil || !errors.Is(err, pluginlife.ErrOperation) {
			t.Error("invalid content not rejected before dispatch")
		}
	}
	if logged != 6 || calls.Load() != 6 {
		t.Fatalf("logs=%d calls=%d", logged, calls.Load())
	}
}

func TestModelServiceEmbeddingCapabilities(t *testing.T) {
	server, _ := completeStream(t)
	_, client := registerModel(t, seedStreamingModel(t, server), nil)
	target, _, err := client.EmbeddingSession(t.Context(), Scope{})
	if err != nil || target.Streaming || target.InlineMedia || !target.HasCapability("stream") {
		t.Fatalf("effective embedding capabilities: %+v %v", target, err)
	}
}
