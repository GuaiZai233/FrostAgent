//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestModelExtensionHTTPChunksAndEmbeddingBatches(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-chunks")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	const nextModel = "ts-new-model"
	text := strings.Repeat("❄🦊雨\"\\\n", 700)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || r.Header.Get("Authorization") != "Bearer "+modelFixtureTSKey {
			t.Error("guest sent invalid JSON or used the wrong key")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			if len(q.Messages) != 1 || q.Messages[0].Content != text {
				t.Error("chunked request changed content")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}}}})
		case "/v1/embeddings":
			if len(q.Input) != 1 || q.Input[0] != q.Model {
				t.Error("a batch used another snapshot's model")
			}
			vector := make([]float32, 1536)
			for i := range vector {
				vector[i] = 0.125
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	h := modelFixtureDefinition(t, m, rt, graph, server.URL, modelFixturePluginID)
	models := rt.Engine.Models
	reply, err := models.Dialogue(3*time.Second).Chat(t.Context(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: text}}})
	if err != nil || reply == nil || reply.Message.Content != text {
		t.Fatalf("chunked response mismatch: %v", err)
	}
	first, pinned, err := models.EmbeddingSession(t.Context(), modelservice.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(embed func(context.Context, core.EmbeddingRequest) (*core.EmbeddingResponse, error), want string) {
		t.Helper()
		res, err := embed(t.Context(), core.EmbeddingRequest{Input: []string{want}})
		if err != nil || res == nil || len(res.Vectors) != 1 || len(res.Vectors[0]) != 1536 || res.Vectors[0][1535] != 0.125 {
			t.Fatalf("chunked embedding: %v", err)
		}
	}
	check(pinned.Embed, modelFixtureTSModel)
	if err := h.Update(modelts.Config{Endpoint: server.URL, Model: nextModel, APIKey: modelFixtureTSKey}); err != nil {
		t.Fatal(err)
	}
	check(pinned.Embed, modelFixtureTSModel)
	second, current, err := models.EmbeddingSession(t.Context(), modelservice.Scope{})
	if err != nil || second.EmbeddingFingerprint == first.EmbeddingFingerprint {
		t.Fatalf("stale vector space: %v", err)
	}
	check(current.Embed, nextModel)
}

func TestModelExtensionMediaFailureAndLimits(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-errors")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	ts := newTSModelMock(t)
	modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	models := rt.Engine.Models
	dialogue := models.Dialogue(2 * time.Second)
	if out, err := dialogue.Chat(t.Context(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-error"}}}); out != nil || err == nil {
		t.Fatal("upstream 429 returned success")
	} else if code, ok := modelservice.HTTPStatus(err); !ok || code != 429 || !modelservice.Retryable(err) || strings.Contains(err.Error(), modelFixtureTSKey) || strings.Contains(err.Error(), "private upstream body") {
		t.Fatalf("unsafe or missing HTTP status: %v", err)
	}
	var partial string
	out, err := models.Provider(modelservice.WorkloadDialogue, 2*time.Second).Stream(t.Context(), core.ChatRequest{
		Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-cut"}}, Tools: []core.Tool{{Name: "ts_echo"}},
	}, func(_ context.Context, text string) error { partial += text; return nil })
	if out != nil || !errors.Is(err, modelservice.ErrFailed) || partial != "partial" {
		t.Fatalf("incomplete SSE returned a final response: %+v %q %v", out, partial, err)
	}
	before := ts.calls.Load()
	if out, err := models.Provider(modelservice.WorkloadMemoryExtract, time.Second).Chat(t.Context(), core.ChatRequest{MaxTokens: 8192}); out != nil || !errors.Is(err, modelservice.ErrInputTooLong) || ts.calls.Load() != before {
		t.Fatalf("impossible memory window: %v", err)
	}
	media := []core.ContentPart{
		{Type: "text", Text: "look"},
		{Type: "image_url", ImageURL: &core.ImageURL{URL: "data:image/png;base64,YQ=="}},
		{Type: "input_audio", InputAudio: &core.InputAudio{Data: "Yg==", Format: "wav"}},
		{Type: "video_url", VideoURL: &core.VideoURL{URL: "data:video/mp4;base64,Yw=="}},
	}
	out, err = models.Provider(modelservice.WorkloadMedia, 2*time.Second).Chat(t.Context(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: media}}, BoundedOutput: true, MaxTokens: 1})
	if err != nil || out == nil || out.Message.Content != "media-ok" || !out.OutputTruncated {
		t.Fatalf("media or output limit lost: %+v %v", out, err)
	}
	usage, err := rt.Engine.TokenUsage.Snapshot(t.Context())
	if err != nil || usage.Incomplete {
		t.Fatalf("usage unavailable: %v", err)
	}
	var requests int64
	for _, row := range usage.Modules {
		requests += row.Requests
		if row.Module == "vision" && (row.Requests != 1 || row.Total.UnestimatedRequests != 1) {
			t.Fatalf("media usage: %+v", row)
		}
	}
	if requests != 1 {
		t.Fatalf("counted failed responses: %d", requests)
	}
}

func TestModelExtensionRealAgentTurn(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-agent")
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, info.ID, official.server.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	run := func(input string) llm.AgentRunResult {
		t.Helper()
		return rt.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: input}}, llm.RunContext{
			InstanceID: info.ID, SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "fixture-actor",
		})
	}
	checkReply := func(input, want string) {
		t.Helper()
		if result := run(input); result.Error != nil || result.Content != want {
			t.Fatalf("%s: error=%v reply=%q", input, result.Error, result.Content)
		}
	}
	checkReply("before", "official-reply")
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	if result := run("waiting"); !errors.Is(result.Error, pluginlife.ErrRetired) || !result.LLMFailed {
		t.Fatalf("agent accepted a missing provider: %v", result.Error)
	}
	ts := newTSModelMock(t)
	modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	checkReply("hello", "ts-reply")
	// The filtered and truncated replies carry the same executable tool as
	// the valid response. Neither may cause a tool or follow-up request.
	if result := run("ts-agent-filtered"); result.Error == nil || !result.LLMFailed {
		t.Fatalf("filtered reply accepted: %+v", result)
	}
	if rows, err := rt.Engine.ToolHistory.Export(t.Context()); err != nil || len(rows) != 0 || ts.calls.Load() != 2 {
		t.Fatalf("filtered tool dispatched: rows=%d calls=%d err=%v", len(rows), ts.calls.Load(), err)
	}
	checkReply("ts-agent-truncated", "agent-text")
	if rows, err := rt.Engine.ToolHistory.Export(t.Context()); err != nil || len(rows) != 0 || ts.calls.Load() != 3 {
		t.Fatalf("truncated tool dispatched: rows=%d calls=%d err=%v", len(rows), ts.calls.Load(), err)
	}
	checkReply("ts-agent-tool", "ts-tool-done")
	rows, err := rt.Engine.ToolHistory.Export(t.Context())
	if err != nil || len(rows) != 1 || rows[0].Tool != "get_frostagent_info" || rows[0].State != "complete" || ts.calls.Load() != 5 || official.calls.Load() != 1 {
		t.Fatalf("unexpected tool history or provider: rows=%d TS=%d official=%d err=%v", len(rows), ts.calls.Load(), official.calls.Load(), err)
	}
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	checkReply("after", "official-reply")
	if official.calls.Load() != 2 || ts.calls.Load() != 5 {
		t.Fatal("restored agent used the wrong provider")
	}
}
