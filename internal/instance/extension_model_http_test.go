//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func modelHTTPRuntime(t *testing.T, m *Manager, serve http.HandlerFunc) *Runtime {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+modelFixtureTSKey || r.Method != http.MethodPost {
			t.Error("unexpected credential or request method")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	info := create(t, m, "model-http")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	modelFixtureDefinition(t, m, rt, graph, server.URL, modelFixturePluginID)
	return rt
}

func TestModelExtensionStreamEscaping(t *testing.T) {
	const prefix = `data: {"choices":[{"delta":{"content":"`
	const suffix = `"},"finish_reason":"stop"}]}` + "\n"
	fill := 2048 - len(prefix) - len(suffix)
	texts := []string{strings.Repeat("x", 800), strings.Repeat("<", 800),
		strings.Repeat("&", 511) + "🦊" + strings.Repeat("<>雨\"\\", 120),
		strings.Repeat("\"", fill/2), strings.Repeat(">", fill), strings.Repeat(">", fill+1)}
	rt := modelHTTPRuntime(t, testManager(t), func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil || !q.Stream || len(q.Messages) != 1 {
			t.Error("expected one streaming request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Keep angle brackets literal on the upstream wire.
		w.Header().Set("Content-Type", "text/event-stream")
		text := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(q.Messages[0].Content)
		_, _ = io.WriteString(w, prefix+text+suffix+"\ndata: [DONE]\n\n")
	})
	p := rt.Engine.Models.Provider(modelservice.WorkloadDialogue, 5*time.Second)
	for i, text := range texts {
		var got strings.Builder
		out, err := p.Stream(t.Context(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: text}}}, func(_ context.Context, s string) error {
			got.WriteString(s)
			return nil
		})
		if len(text) > fill {
			if err == nil || out != nil || got.Len() != 0 {
				t.Fatal("oversized line delivered a fragment or final response")
			}
		} else if err != nil || out == nil || out.Message.Content != text || got.String() != text {
			t.Fatalf("case %d: got %d delta bytes, want %d, err=%v", i, got.Len(), len(text), err)
		}
	}
}

func TestModelExtensionEmbeddingRecovery(t *testing.T) {
	checkModelExtensionEmbedding(t, testManager(t))
}

func TestPostgresModelExtensionEmbeddingRecovery(t *testing.T) {
	checkModelExtensionEmbedding(t, postgresRestoreManager(t))
}

func checkModelExtensionEmbedding(t *testing.T, m *Manager) {
	t.Helper()
	rejections := map[string]struct {
		status         int
		body           string
		tooLong, retry bool
	}{
		"large":         {413, "", true, false},
		"context":       {400, "context_length_exceeded", true, false},
		"tokens":        {422, "Too Many Tokens", true, false},
		"invalid":       {400, "malformed input", false, false},
		"invalid-model": {422, "invalid model", false, false},
		"auth":          {401, "context_length_exceeded", false, false},
		"quota":         {429, "quota", false, true},
		"unavailable":   {503, "unavailable", false, true},
	}
	var attempts, zeroAttempts atomic.Int32
	rt := modelHTTPRuntime(t, m, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if r.URL.Path != "/v1/embeddings" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Input) != 1 {
			t.Error("expected a single embedding input")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		input := req.Input[0]
		if rejection, ok := rejections[input]; ok {
			w.WriteHeader(rejection.status)
			fmt.Fprint(w, rejection.body+" private upstream body "+modelFixtureTSKey)
			return
		}
		if input == "disconnect" || (input == "recover" && attempts.Add(1) == 1) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		switch input {
		case "short-read":
			w.Header().Set("Content-Length", "200")
			fmt.Fprint(w, `{"data":[`)
		case "zero":
			zeroAttempts.Add(1)
			fmt.Fprint(w, `{"data":[{"embedding":[0,0]}]}`)
		case "tiny":
			fmt.Fprint(w, `{"data":[{"embedding":[1e-60,0]}]}`)
		default:
			fmt.Fprint(w, `{"data":[{"embedding":[0,1]}]}`)
		}
	})
	ctx := t.Context()
	_, provider, err := rt.Engine.Models.EmbeddingSession(ctx, modelservice.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	failure := func(input string) error {
		t.Helper()
		res, err := provider.Embed(ctx, core.EmbeddingRequest{Input: []string{input}})
		if err == nil || res != nil {
			t.Fatalf("invalid embedding accepted for %s", input)
		}
		if strings.Contains(err.Error(), modelFixtureTSKey) || strings.Contains(err.Error(), "private upstream body") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Fatal("private upstream context escaped through the model service")
		}
		return err
	}
	for input, want := range rejections {
		err := failure(input)
		if status, ok := modelservice.HTTPStatus(err); !ok || status != want.status || modelservice.InputTooLong(err) != want.tooLong || modelservice.Retryable(err) != want.retry {
			t.Fatalf("wrong classification for %s: %v", input, err)
		}
	}
	for _, input := range []string{"disconnect", "short-read"} {
		if err := failure(input); !errors.Is(err, modelservice.ErrTemporary) || !modelservice.Retryable(err) {
			t.Fatalf("lost transport failure for %s: %v", input, err)
		}
	}
	for _, input := range []string{"zero", "tiny"} {
		if err := failure(input); !errors.Is(err, modelservice.ErrFailed) || modelservice.Retryable(err) {
			t.Fatalf("invalid vector classification for %s: %v", input, err)
		}
	}

	// Search starts one real rebuild per owner. Wait for its worker without
	// starting the periodic scanner or changing the consumer's retry policy.
	scope := runtimescope.New(nil, nil, nil)
	t.Cleanup(func() { scope.Cancel(); scope.Wait() })
	store := memory.NewSQLStore(m.db, rt.Engine.InstanceID)
	groups := memory.NewSQLGroupManager(m.db, rt.Engine.InstanceID, scope)
	indexes, err := memory.NewEmbeddings(scope, store, groups, rt.Engine.Models, nil)
	if err != nil {
		t.Fatal(err)
	}
	build := func(owner string, inputs ...string) memory.SearchScope {
		t.Helper()
		s := memory.SearchScope{Type: memory.ScopePrivate, Owner: owner}
		for _, input := range inputs {
			if err := store.Save(memory.MemoryEntry{ID: "fixture-" + input, Owner: owner, Content: input, Source: memory.SourceManual}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := indexes.Search(ctx, s, "probe", 10); !errors.Is(err, memory.ErrEmbeddingNotReady) {
			t.Fatalf("initial search: %v", err)
		}
		indexes.Wait()
		return s
	}
	good := build("synthetic-good", "large", "context", "tokens", "recover")
	hits, err := indexes.Search(ctx, good, "probe", 10)
	if err != nil || len(hits) != 1 || hits[0].Content != "recover" || attempts.Load() != 2 {
		t.Fatalf("rebuild failed to skip long inputs and retry disconnect: hits=%v attempts=%d err=%v", hits, attempts.Load(), err)
	}
	bad := build("synthetic-bad", "zero")
	if hits, err := indexes.Search(ctx, bad, "probe", 10); !errors.Is(err, memory.ErrEmbeddingNotReady) || len(hits) != 0 || zeroAttempts.Load() != 2 {
		t.Fatalf("zero vector reached ready index: hits=%v attempts=%d err=%v", hits, zeroAttempts.Load(), err)
	}
}

func TestModelExtensionUsageAndFilteredStream(t *testing.T) {
	checkModelExtensionUsage(t, testManager(t))
}

func TestPostgresModelExtensionUsageAndFilteredStream(t *testing.T) {
	checkModelExtensionUsage(t, postgresRestoreManager(t))
}

func checkModelExtensionUsage(t *testing.T, m *Manager) {
	t.Helper()
	var chat, embed atomic.Int32
	rt := modelHTTPRuntime(t, m, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			switch chat.Add(1) {
			case 1:
				fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":3,"prompt_cache_hit_tokens":9}}`)
			case 2:
				fmt.Fprint(w, `{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":0,"total_tokens":20}}`)
			case 3:
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"x","function":{"name":"must_not_run","arguments":"{}"}}]}}]}`+"\n\n")
				fmt.Fprint(w, `data: {"choices":[{"finish_reason":"content_filter","delta":{"content":"filtered"}}]}`+"\n\n")
				fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`+"\n\ndata: [DONE]\n\n")
			default:
				t.Error("unexpected chat retry")
			}
		case "/v1/embeddings":
			switch embed.Add(1) {
			case 1:
				fmt.Fprint(w, `{"data":[{"embedding":[1,0]}],"usage":{"prompt_tokens":4}}`)
			case 2:
				fmt.Fprint(w, `{"data":[],"usage":{"prompt_tokens":20,"total_tokens":20}}`)
			default:
				t.Error("unexpected embedding retry")
			}
		default:
			t.Error("unexpected endpoint")
		}
	})
	ctx := t.Context()
	models := rt.Engine.Models
	p := models.Provider(modelservice.WorkloadDialogue, 5*time.Second)
	_, e, err := models.EmbeddingSession(ctx, modelservice.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	req := core.EmbeddingRequest{Input: []string{"sample"}}
	if res, err := p.Chat(ctx, core.ChatRequest{}); err != nil || res == nil || res.Usage == nil || res.Usage.TotalTokens != 15 {
		t.Fatalf("incomplete chat usage: %v %v", res, err)
	}
	if res, err := e.Embed(ctx, req); err != nil || res == nil || res.Usage == nil || res.Usage.TotalTokens != 4 {
		t.Fatalf("incomplete embedding usage: %v %v", res, err)
	}
	check := func(want tokenusage.Module) {
		t.Helper()
		snap, err := rt.Engine.TokenUsage.Snapshot(ctx)
		if err != nil || snap.Incomplete {
			t.Fatalf("missing statistics: %v", err)
		}
		for _, row := range snap.Modules {
			if row.Module == want.Module {
				if row != want {
					t.Fatalf("usage %+v, want %+v", row, want)
				}
				return
			}
		}
		t.Fatalf("missing %s statistics", want.Module)
	}
	chatUsage := tokenusage.Module{Module: "dialogue", Requests: 1, Input: tokenusage.Counter{Value: 12}, Output: tokenusage.Counter{Value: 3}, Total: tokenusage.Counter{Value: 15}, Cached: tokenusage.Counter{Value: 9}, CacheHits: tokenusage.Counter{Value: 1}}
	embedUsage := tokenusage.Module{Module: "embedding", Requests: 1, Input: tokenusage.Counter{Value: 4}, Total: tokenusage.Counter{Value: 4}, Cached: tokenusage.Counter{UnestimatedRequests: 1}, CacheHits: tokenusage.Counter{UnestimatedRequests: 1}}
	check(chatUsage)
	check(embedUsage)
	if res, err := p.Chat(ctx, core.ChatRequest{}); res != nil || !errors.Is(err, modelservice.ErrFailed) {
		t.Fatalf("empty choices delivered: %v %v", res, err)
	}
	if res, err := e.Embed(ctx, req); res != nil || !errors.Is(err, modelservice.ErrFailed) {
		t.Fatalf("empty embedding delivered: %v %v", res, err)
	}
	for _, want := range []*tokenusage.Module{&chatUsage, &embedUsage} {
		want.Requests++
		want.Input.Value += 20
		want.Total.Value += 20
		want.Cached.UnestimatedRequests++
		want.CacheHits.UnestimatedRequests++
		check(*want)
	}
	res, err := models.Provider(modelservice.WorkloadSubagent, 5*time.Second).Stream(ctx, core.ChatRequest{}, func(context.Context, string) error {
		t.Error("filtered terminal event emitted text")
		return nil
	})
	if res != nil || !errors.Is(err, modelservice.ErrFailed) {
		t.Fatalf("filtered stream delivered: %v %v", res, err)
	}
	check(tokenusage.Module{Module: "subagent", Requests: 1, Input: tokenusage.Counter{Value: 3}, Output: tokenusage.Counter{Value: 2}, Total: tokenusage.Counter{Value: 5}})
}
