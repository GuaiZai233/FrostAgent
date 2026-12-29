//go:build plugins

package instance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// Keep the endpoint, instance and consumer fixed across the provider switch.
func checkModelProviders(t *testing.T, stream bool, serve http.HandlerFunc, check func(*testing.T, *Runtime)) {
	t.Helper()
	var replaced atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := modelFixtureOfficialKey
		if replaced.Load() {
			key = modelFixtureTSKey
		}
		if r.Header.Get("Authorization") != "Bearer "+key || r.Method != http.MethodPost {
			t.Error("wrong provider credential or request method")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	m := testManager(t)
	info := create(t, m, "model-acceptance")
	var capabilities []string
	if stream {
		capabilities = append(capabilities, "stream")
	}
	seedInstanceOfficialCatalog(t, m, info.ID, server.URL, capabilities...)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	t.Run("official", func(t *testing.T) { check(t, rt) })
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	replaced.Store(true)
	modelFixtureDefinition(t, m, rt, graph, server.URL, modelFixturePluginID)
	t.Run("typescript", func(t *testing.T) { check(t, rt) })
}

func TestModelAcceptanceHTTPWait(t *testing.T) {
	for _, mode := range []string{"delayed", "sse", "consumer", "consumer-sse", "over-ten-seconds"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			stream := strings.HasSuffix(mode, "sse")
			serve := func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request struct{ Stream bool }
				if json.NewDecoder(r.Body).Decode(&request) != nil || request.Stream != stream {
					t.Error("unexpected upstream request")
					return
				}
				wait := func(d time.Duration) bool {
					select {
					case <-r.Context().Done():
						return false
					case <-time.After(d):
						return true
					}
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					for range 4 {
						if !wait(time.Second) {
							return
						}
						fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}`+"\n\n")
						w.(http.Flusher).Flush()
					}
					fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				delay := 4 * time.Second
				if mode == "over-ten-seconds" {
					delay = 10500 * time.Millisecond
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				if wait(delay) {
					io.WriteString(w, `{"choices":[{"message":{"content":"xxxx"},"finish_reason":"stop"}]}`)
				}
			}
			check := func(t *testing.T, rt *Runtime) {
				calls.Store(0)
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				if strings.HasPrefix(mode, "consumer") {
					probe := registerModelProbe(t, rt)
					op := "chat"
					if stream {
						op = "stream"
					}
					value, err := probe.Load().ServiceByName("modelprobe").CallOperation(ctx, op, nil)
					if err != nil || !strings.Contains(fmt.Sprint(value), "xxxx") || calls.Load() != 1 {
						t.Fatalf("consumer wait: %v, requests=%d", err, calls.Load())
					}
					return
				}
				provider := rt.Engine.Models.Dialogue(12 * time.Second)
				req := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "wait"}}}
				var reply *core.ChatResponse
				var err error
				var parts []string
				if stream {
					reply, err = provider.Stream(ctx, req, func(_ context.Context, text string) error {
						parts = append(parts, text)
						return nil
					})
				} else {
					reply, err = provider.Chat(ctx, req)
				}
				if err != nil || reply == nil || reply.Message.Content != "xxxx" || calls.Load() != 1 ||
					stream && !slices.Equal(parts, []string{"x", "x", "x", "x"}) {
					t.Fatalf("model wait: %v, increments=%d requests=%d", err, len(parts), calls.Load())
				}
			}
			if mode == "delayed" || mode == "sse" {
				checkModelProviders(t, stream, serve, check)
			} else {
				check(t, modelHTTPRuntime(t, testManager(t), serve))
			}
		})
	}
}

func TestModelAcceptanceLargePayload(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 192, 192))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(img.Pix); i += 4 {
		color := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(color), byte(color>>8), byte(color>>16), 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil || buf.Len() < 110000 {
		t.Fatalf("invalid PNG fixture: bytes=%d err=%v", buf.Len(), err)
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	vector := make([]float32, 3072)
	for i := range vector {
		vector[i] = (rng.Float32()*2 - 1) / 16
	}
	wire, err := json.Marshal(vector)
	if err != nil || len(wire) < 37376 {
		t.Fatalf("invalid vector fixture: bytes=%d err=%v", len(wire), err)
	}
	batchInput := strings.Repeat("image feature ", 3000)
	var chat, embed atomic.Int32
	t.Logf("PNG: %d bytes, vector: %d bytes", buf.Len(), len(wire))
	var probe *atomic.Pointer[pluginlife.Run]
	checkModelProviders(t, false, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			chat.Add(1)
			var req struct {
				Messages []struct{ Content []core.ContentPart }
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 1 || len(req.Messages[0].Content) != 2 ||
				req.Messages[0].Content[1].ImageURL == nil || req.Messages[0].Content[1].ImageURL.URL != url {
				t.Error("PNG did not arrive intact")
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"seen"}}]}`)
		case "/v1/embeddings":
			embed.Add(1)
			var req struct{ Input []string }
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("invalid embedding request")
				return
			}
			if slices.Equal(req.Input, []string{batchInput, batchInput, batchInput}) {
				fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%s},{"index":1,"embedding":%s},{"index":2,"embedding":%s}],"usage":{"prompt_tokens":3,"total_tokens":3}}`, wire, wire, wire)
				return
			}
			if !slices.Equal(req.Input, []string{"fixture"}) {
				t.Error("truncated embedding input")
				return
			}
			fmt.Fprintf(w, `{"data":[{"index":0,"embedding":%s}],"usage":{"prompt_tokens":3,"total_tokens":3}}`, wire)
		default:
			t.Error("unexpected upstream operation")
		}
	}, func(t *testing.T, rt *Runtime) {
		chat.Store(0)
		t.Run("png", func(t *testing.T) {
			parts := []core.ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &core.ImageURL{URL: url}}}
			out, err := rt.Engine.Models.Provider(modelservice.WorkloadVision, 12*time.Second).Chat(t.Context(), core.ChatRequest{
				Messages: []core.ChatMessage{{Role: core.RoleUser, Content: parts}},
			})
			if err != nil || out == nil || out.Message.Content != "seen" || chat.Load() != 1 {
				t.Fatalf("PNG %d bytes: %v, requests=%d", buf.Len(), err, chat.Load())
			}
		})
		t.Run("embedding", func(t *testing.T) {
			embed.Store(0)
			_, p, err := rt.Engine.Models.EmbeddingSession(t.Context(), modelservice.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.Embed(t.Context(), core.EmbeddingRequest{Input: []string{"fixture"}})
			if err != nil || out == nil || len(out.Vectors) != 1 || !slices.Equal(out.Vectors[0], vector) || embed.Load() != 1 {
				t.Fatalf("3072 dimensions, %d bytes: %v, requests=%d", len(wire), err, embed.Load())
			}
		})
		t.Run("consumer-batch", func(t *testing.T) {
			embed.Store(0)
			if probe == nil {
				probe = registerModelProbe(t, rt)
			}
			adapterWaitState(t, rt.assembly.lifecycle, "test-model-probe", pluginlife.Active)
			value, err := probe.Load().ServiceByName("modelprobe").CallOperation(t.Context(), "embed", batchInput)
			raw, _ := json.Marshal(value)
			var summaries [][]float32
			if err != nil || json.Unmarshal(raw, &summaries) != nil || len(summaries) != 3 || embed.Load() != 1 {
				t.Fatalf("TS batch: %v, requests=%d", err, embed.Load())
			}
			for _, row := range summaries {
				if !slices.Equal(row, []float32{3072, vector[0], vector[len(vector)-1]}) {
					t.Fatal("TS consumer received incomplete vectors")
				}
			}
		})
	})
}

func TestModelAcceptanceQueuedConsumer(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	rt := modelHTTPRuntime(t, testManager(t), func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			io.WriteString(w, `{"choices":[{"message":{"content":"ready"},"finish_reason":"stop"}]}`)
		}
	})
	probe := registerModelProbe(t, rt).Load().ServiceByName("modelprobe")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := rt.Engine.Models.Dialogue(12*time.Second).Chat(ctx, core.ChatRequest{
			Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "first"}},
		})
		first <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first request never reached the provider")
	}
	// The probe snapshots and resolves the model before chat. Its first
	// metadata call must wait for the busy provider without spending JS time.
	value, err := probe.CallOperation(ctx, "chat", nil)
	if firstErr := <-first; firstErr != nil || err != nil || !strings.Contains(fmt.Sprint(value), "ready") || calls.Load() != 2 {
		t.Fatalf("queued consumer: first=%v second=%v requests=%d", firstErr, err, calls.Load())
	}
}

func TestModelAcceptanceRequestDeadline(t *testing.T) {
	canceled := make(chan struct{})
	rt := modelHTTPRuntime(t, testManager(t), func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(4 * time.Second):
			t.Error("upstream still waiting after the deadline")
		}
	})
	out, err := rt.Engine.Models.Dialogue(600*time.Millisecond).Chat(t.Context(), core.ChatRequest{
		Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "deadline"}},
	})
	if out != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline was not preserved: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("deadline did not interrupt the upstream request")
	}
}
