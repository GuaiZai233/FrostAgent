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
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

const (
	modelFixturePluginID    = "fixture-ts-model"
	modelFixtureArtifact    = "extension-model"
	modelFixtureOfficialID  = "fixture-official-endpoint"
	modelFixtureEntryID     = "official-model-entry"
	modelFixtureOfficialMD  = "official-model"
	modelFixtureOfficialKey = "synthetic-official-key"
	modelFixtureTSModel     = "ts-model"
	modelFixtureTSKey       = "synthetic-ts-key"
)

var (
	modelFixtureCapabilities = []string{"model.config", "network.http", "model.emit"}
	modelFixtureOperations   = []string{"snapshot", "resolve", "chat", "stream", "embed"}
)

func modelExtensionSpec() pluginpoc.ExtensionSpec {
	return pluginpoc.ExtensionSpec{
		ProvidesServices: []pluginpoc.ExtensionServiceSpec{
			{Name: modelservice.Name, Operations: modelFixtureOperations},
		},
		Capabilities: modelFixtureCapabilities,
	}
}

type officialModelMock struct {
	server *httptest.Server
	calls  atomic.Int32
}

func newOfficialModelMock(t *testing.T) *officialModelMock {
	t.Helper()
	mock := &officialModelMock{}
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+modelFixtureOfficialKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != modelFixtureOfficialMD || request.Stream {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"official-reply"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

func seedInstanceOfficialCatalog(t *testing.T, m *Manager, instanceID, baseURL string, extraCapabilities ...string) {
	t.Helper()
	shared := modelrouter.NewSQL(m.db, "")
	cfg := shared.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{
		ID: modelFixtureOfficialID, DisplayName: "Official endpoint", BaseURL: baseURL + "/v1", Enabled: true,
	}}
	cfg.Models = []modelrouter.Model{{
		ID: modelFixtureEntryID, DisplayName: "Official model", EndpointID: modelFixtureOfficialID,
		UpstreamModel: modelFixtureOfficialMD, Enabled: true, Capabilities: append([]string{"text", "tools", "vision"}, extraCapabilities...),
	}}
	if err := shared.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.SetDraftEndpointSecret(modelFixtureOfficialID, modelFixtureOfficialKey); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Publish(); err != nil {
		t.Fatal(err)
	}
	routes := modelrouter.NewSQL(m.db, instanceID)
	rcfg := routes.Draft()
	for _, workload := range modelrouter.Workloads {
		rcfg.GlobalBindings[workload] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: modelFixtureEntryID}
	}
	if err := routes.SaveDraft(rcfg); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Publish(); err != nil {
		t.Fatal(err)
	}
}

type tsModelMock struct {
	t           *testing.T
	server      *httptest.Server
	key         atomic.Value
	calls       atomic.Int32
	embedCalls  atomic.Int32
	streamStart chan struct{}
	cancelDone  chan struct{}
	disableDone chan struct{}
	lateArrived chan struct{}
	lateRelease chan struct{}
	serverSeen  atomic.Int32
}

func newTSModelMock(t *testing.T) *tsModelMock {
	t.Helper()
	mock := &tsModelMock{
		t:           t,
		streamStart: make(chan struct{}),
		cancelDone:  make(chan struct{}),
		disableDone: make(chan struct{}),
		lateArrived: make(chan struct{}),
		lateRelease: make(chan struct{}),
	}
	mock.key.Store(modelFixtureTSKey)
	mock.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mock.calls.Add(1)
		key, _ := mock.key.Load().(string)
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/embeddings":
			mock.embedCalls.Add(1)
			var request struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != modelFixtureTSModel || len(request.Input) != 2 {
				http.Error(w, "bad embedding request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,1]}],"usage":{"prompt_tokens":4,"total_tokens":4}}`)
		case "/v1/chat/completions":
			var request struct {
				Model    string `json:"model"`
				Stream   bool   `json:"stream"`
				Messages []struct {
					Role       string          `json:"role"`
					Content    json.RawMessage `json:"content"`
					ToolCallID string          `json:"tool_call_id"`
				} `json:"messages"`
				Tools []struct {
					Type     string `json:"type"`
					Function struct {
						Name       string `json:"name"`
						Parameters any    `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != modelFixtureTSModel {
				http.Error(w, "bad chat request", http.StatusBadRequest)
				return
			}
			mode := ""
			if len(request.Messages) > 0 {
				last := request.Messages[len(request.Messages)-1]
				mode, _ = modelRawString(last.Content)
				if len(last.Content) > 0 && last.Content[0] == '[' {
					var media []core.ContentPart
					if json.Unmarshal(last.Content, &media) != nil || len(media) != 4 || media[0].Text != "look" || media[1].ImageURL == nil || media[1].ImageURL.URL != "data:image/png;base64,YQ==" || media[2].InputAudio == nil || media[2].InputAudio.Data != "Yg==" || media[3].VideoURL == nil || media[3].VideoURL.URL != "data:video/mp4;base64,Yw==" {
						http.Error(w, "bad media", http.StatusBadRequest)
						return
					}
					mode = "ts-media"
				}
				if last.Role == "tool" && last.ToolCallID == "ts-call-1" && mode == "ts-tool-result" {
					mode = "ts-tool-done"
				}
				if last.Role == "tool" && last.ToolCallID == "agent-model" && strings.Contains(mode, `"upstream_model":"ts-model"`) {
					mode = "ts-tool-done"
				}
			}
			if request.Stream {
				mock.serveStream(w, r, mode, request.Tools)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "ts-agent-truncated", "ts-agent-filtered", "ts-agent-tool":
				available := false
				for _, tool := range request.Tools {
					if tool.Function.Name == "get_frostagent_info" {
						available = true
					}
				}
				if !available {
					http.Error(w, "agent tool missing", http.StatusBadRequest)
					return
				}
				finish := "tool_calls"
				if mode == "ts-agent-truncated" {
					finish = "length"
				} else if mode == "ts-agent-filtered" {
					finish = "content_filter"
				}
				fmt.Fprintf(w, `{"choices":[{"finish_reason":%q,"message":{"role":"assistant","content":"agent-text","tool_calls":[{"id":"agent-model","type":"function","function":{"name":"get_frostagent_info","arguments":"{\"section\":\"model\"}"}}]}}]}`, finish)
			case "ts-error":
				http.Error(w, "private upstream body "+key, http.StatusTooManyRequests)
			case "ts-media":
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"media-ok"},"finish_reason":"length"}]}`)
			case "ts-late":
				close(mock.lateArrived)
				select {
				case <-mock.lateRelease:
				case <-time.After(5 * time.Second):
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ts-late-reply"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			case "ts-tool":
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"ts-call-1","type":"function","function":{"name":"ts_echo","arguments":"{\"value\":\"ok\"}"}}]}}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)
			case "ts-tool-done":
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ts-tool-done"}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
			default:
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ts-reply"}}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

func modelRawString(raw json.RawMessage) (string, bool) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func (m *tsModelMock) serveStream(w http.ResponseWriter, r *http.Request, mode string, tools []struct {
	Type     string `json:"type"`
	Function struct {
		Name       string `json:"name"`
		Parameters any    `json:"parameters"`
	} `json:"function"`
}) {
	if len(tools) == 0 || tools[0].Function.Name != "ts_echo" {
		http.Error(w, "tools missing from stream request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	switch mode {
	case "ts-cut":
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"function":{"name":"must_not_run"}}]}}]}`+"\n\n")
		flush()
	case "ts-stream":
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"一","tool_calls":[{"index":0,"id":"s-call","type":"function","function":{"name":"stream_","arguments":"{\"a\":"}}]}}]}`+"\n\n")
		flush()
		select {
		case <-m.streamStart:
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			m.t.Errorf("first streamed delta buffered until completion")
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"二","tool_calls":[{"index":0,"function":{"name":"tool","arguments":"\"ok\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":5,"total_tokens":7,"prompt_tokens_details":{"cached_tokens":0}}}`+"\n\ndata: [DONE]\n\n")
		flush()
	case "ts-cancel", "ts-disable-stream":
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hold"}}]}`+"\n\n")
		flush()
		select {
		case <-r.Context().Done():
			m.serverSeen.Add(1)
			if mode == "ts-cancel" {
				close(m.cancelDone)
			} else {
				close(m.disableDone)
			}
		case <-time.After(3 * time.Second):
			m.t.Errorf("upstream HTTP stream not canceled")
		}
	default:
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"stream-default"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		flush()
	}
}

func modelFixtureDefinition(t *testing.T, m *Manager, rt *Runtime, graph *pluginlife.Manager, endpoint, pluginID string) *modelts.Capabilities {
	t.Helper()
	script := adapterLoadFixture(t, modelFixtureArtifact)
	identity := pluginpoc.ExtensionIdentity{
		Instance: rt.Engine.InstanceID, PluginID: pluginID,
		ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
	}
	handler, err := modelts.NewCapabilities(identity, modelts.Config{Endpoint: endpoint, APIKey: modelFixtureTSKey, Model: modelFixtureTSModel})
	if err != nil {
		t.Fatal(err)
	}
	cfg := ModelExtensionAdapterConfig{
		Capabilities: handler, Identity: identity, Spec: modelExtensionSpec(), Script: script,
		GrantedCapabilities: []string{"model.config", "model.emit"},
	}
	if err := m.RegisterControlledModel(t.Context(), cfg); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("accepted missing network grant: %v", err)
	}
	if _, ok := graph.ServiceStatus(modelservice.Name); ok {
		t.Fatal("partially authorized model service was published")
	}
	cfg.GrantedCapabilities = append([]string(nil), modelFixtureCapabilities...)
	if err := m.RegisterControlledModel(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, pluginID, pluginlife.Active)
	return handler
}

func TestControlledModelExtensionRejectsGenericProvider(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-admission")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	script := adapterLoadFixture(t, modelFixtureArtifact)
	identity := pluginpoc.ExtensionIdentity{Instance: info.ID, PluginID: modelFixturePluginID, ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()}
	server := newTSModelMock(t)
	handler, err := modelts.NewCapabilities(identity, modelts.Config{Endpoint: server.server.URL, APIKey: modelFixtureTSKey, Model: modelFixtureTSModel})
	if err != nil {
		t.Fatal(err)
	}
	for _, grants := range [][]string{nil, modelFixtureCapabilities} {
		_, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
			Runtime: rt, Engine: rt.Engine, Hub: rt.assembly.eventHub, Gate: handler.Gate(),
			Identity: identity, Spec: modelExtensionSpec(), Script: script, GrantedCapabilities: grants,
			SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
		})
		if !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("generic model binding with %d grants: %v", len(grants), err)
		}
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
	if _, ok := graph.ServiceStatus(modelservice.Name); ok || server.calls.Load() != 0 {
		t.Fatal("generic extension occupied the model service or reached upstream")
	}
	modelFixtureDefinition(t, m, rt, graph, server.server.URL, modelFixturePluginID)
	adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
}

func TestControlledModelExtensionStreamCallbackCancellation(t *testing.T) {
	for _, mode := range []string{"deadline", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			m := testManager(t)
			info := create(t, m, "callback")
			if err := m.Enable(info.ID, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[info.ID].runtime
			graph := rt.assembly.lifecycle
			if err := graph.Disable(modelrouter.PluginID); err != nil {
				t.Fatal(err)
			}
			server := newTSModelMock(t)
			grants := modelFixtureDefinition(t, m, rt, graph, server.server.URL, modelFixturePluginID)
			models := rt.Engine.Models
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered, drained := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				out, err := models.Provider(modelservice.WorkloadDialogue, 8*time.Second).Stream(ctx,
					core.ChatRequest{Tools: []core.Tool{{Name: "ts_echo"}}}, func(live context.Context, _ string) error {
						defer close(drained)
						if _, ok := pluginpoc.CapabilityScopeFromContext(live); ok {
							t.Error("grant identity escaped into callback")
						}
						if deadline, ok := live.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
							t.Error("callback missed the VM deadline")
						}
						close(entered)
						<-live.Done()
						return live.Err()
					})
				if out != nil {
					t.Error("canceled callback returned a final response")
				}
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("stream callback did not start")
			}
			limit := 4 * time.Second
			if mode == "revoke" {
				status, _ := graph.Status(modelFixturePluginID)
				script := adapterLoadFixture(t, modelFixtureArtifact)
				if !grants.Gate().Revoke(pluginpoc.CapabilityIdentity{Instance: info.ID, PluginID: modelFixturePluginID,
					Generation: status.Generation, ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()}) {
					t.Fatal("grant missing")
				}
				limit = time.Second
			}
			select {
			case err := <-done:
				if err == nil || ctx.Err() != nil {
					t.Fatalf("stream error=%v parent=%v", err, ctx.Err())
				}
				select {
				case <-drained:
				default:
					t.Fatal("stream returned before the callback drained")
				}
			case <-time.After(limit):
				t.Fatal("blocked callback outlived VM or grant")
			}
			if mode == "revoke" {
				if err := graph.Disable(modelFixturePluginID); err != nil {
					t.Fatal(err)
				}
				if err := graph.Enable(ctx, modelFixturePluginID); err != nil {
					t.Fatal(err)
				}
			}
			probe, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			if _, err := models.Snapshot(probe).Resolve(probe, modelservice.WorkloadDialogue, modelservice.Scope{}); err != nil {
				t.Fatalf("snapshot after cancellation: %v", err)
			}
		})
	}
}

func TestControlledModelExtensionReplacesOfficialRuntimeLifecycle(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "extension-model-runtime")
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, info.ID, official.server.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	if rt == nil || rt.Engine == nil || rt.assembly == nil || rt.assembly.lifecycle == nil || rt.Engine.Models == nil {
		t.Fatal("runtime model service not ready")
	}
	graph := rt.assembly.lifecycle
	engine := rt.Engine
	t.Cleanup(func() { _ = graph.Close() })

	officialStatus := adapterWaitState(t, graph, modelrouter.PluginID, pluginlife.Active)
	consumerStatus := adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	service, ok := graph.ServiceStatus(modelservice.Name)
	if !ok || service.ProviderID != modelrouter.PluginID || service.Generation != officialStatus.Generation {
		t.Fatalf("initial model service: %+v %t", service, ok)
	}
	req := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "official-hello"}}}
	reply, err := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req)
	if err != nil || reply == nil || reply.Message.Content != "official-reply" || official.calls.Load() != 1 {
		t.Fatalf("official initial call: reply=%+v err=%v calls=%d", reply, err, official.calls.Load())
	}

	ts := newTSModelMock(t)
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
	if out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req); out != nil || !errors.Is(callErr, pluginlife.ErrRetired) {
		t.Fatalf("missing model provider call: result=%v err=%v", out != nil, callErr)
	}
	officialBefore := official.calls.Load()
	handler := modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	tsStatus := adapterWaitState(t, graph, modelFixturePluginID, pluginlife.Active)
	recovered := adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	if recovered.Generation == consumerStatus.Generation {
		t.Fatalf("consumer generation was reused: %+v", recovered)
	}
	service, ok = graph.ServiceStatus(modelservice.Name)
	if !ok || service.ProviderID != modelFixturePluginID || service.Generation != tsStatus.Generation || len(service.Operations) != len(modelFixtureOperations) {
		t.Fatalf("TS model service: %+v %t", service, ok)
	}
	// Owning model does not authorize access to the official shared catalog.
	management := httptest.NewServer(m)
	defer management.Close()
	assertModelPreviewsUnavailable(t, management, info.ID, "synthetic-editor", modelFixtureOfficialID, modelFixtureEntryID)
	if official.calls.Load() != officialBefore || ts.calls.Load() != 0 {
		t.Fatal("management preview used a provider after the official plugin was disabled")
	}
	reply, err = engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req)
	if err != nil || reply == nil || reply.Message.Content != "ts-reply" || official.calls.Load() != officialBefore || ts.calls.Load() != 1 {
		t.Fatalf("TS replacement call: reply=%+v err=%v official=%d ts=%d", reply, err, official.calls.Load()-officialBefore, ts.calls.Load())
	}

	// The TypeScript plugin's own credential can rotate without touching the
	// official catalog or its independently stored secret.
	pinned := engine.Models.Snapshot(t.Context())
	original, err := pinned.Resolve(t.Context(), modelservice.WorkloadEmbedding, modelservice.Scope{})
	if err != nil || original.EmbeddingFingerprint == "" || original.Streaming || original.InlineMedia {
		t.Fatalf("original embedding target: %+v err=%v", original, err)
	}
	rotated := "synthetic-ts-rotated-key"
	config := modelts.Config{Endpoint: ts.server.URL, APIKey: rotated, Model: modelFixtureTSModel}
	if err := handler.Update(config); err != nil {
		t.Fatal(err)
	}
	// A new credential must not leak into an already pinned turn.
	if _, err := engine.Models.Dialogue(time.Second).Chat(engine.Models.WithSnapshot(t.Context(), pinned), req); err != nil {
		t.Fatalf("pinned credential: %v", err)
	}
	if next := engine.Models.Snapshot(t.Context()); next.CatalogRevision() <= pinned.CatalogRevision() {
		t.Fatal("credential change did not advance revision")
	}
	ts.key.Store(rotated)
	if _, err := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req); err != nil {
		t.Fatalf("rotated plugin credential: %v", err)
	}
	if official.calls.Load() != officialBefore {
		t.Fatal("TS calls contacted the official endpoint")
	}

	// Tool-call round trip through the real public request shape.
	tool := core.Tool{Name: "ts_echo", Description: "echo one value", Parameters: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}
	toolReq := core.ChatRequest{
		Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-tool"}},
		Tools:    []core.Tool{tool},
	}
	first, err := engine.Models.Provider(modelservice.WorkloadSubagent, time.Second).Chat(t.Context(), toolReq)
	if err != nil || first == nil || len(first.Message.ToolCalls) != 1 || first.Message.ToolCalls[0].ID != "ts-call-1" ||
		first.Message.ToolCalls[0].Function.Name != "ts_echo" || first.Message.ToolCalls[0].Function.Arguments != `{"value":"ok"}` ||
		first.Usage == nil || first.Usage.TotalTokens != 5 {
		t.Fatalf("TS tool call: %+v err=%v", first, err)
	}
	secondReq := core.ChatRequest{
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "ts-tool"},
			{Role: core.RoleAssistant, ToolCalls: first.Message.ToolCalls},
			{Role: core.RoleTool, ToolCallID: "ts-call-1", Content: "ts-tool-result"},
		},
		Tools: []core.Tool{tool},
	}
	second, err := engine.Models.Provider(modelservice.WorkloadSubagent, time.Second).Chat(t.Context(), secondReq)
	if err != nil || second == nil || second.Message.Content != "ts-tool-done" || second.Usage == nil || second.Usage.TotalTokens != 7 {
		t.Fatalf("TS tool result round trip: %+v err=%v", second, err)
	}

	// Embedding through the same public client shape used by memory workers.
	target, embeddings, err := engine.Models.EmbeddingSession(t.Context(), modelservice.Scope{})
	if err != nil || target.EmbeddingFingerprint != original.EmbeddingFingerprint || target.UpstreamModel != modelFixtureTSModel {
		t.Fatalf("TS embedding target: %+v err=%v", target, err)
	}
	vectors, err := embeddings.Embed(t.Context(), core.EmbeddingRequest{Input: []string{"a", "b"}})
	if err != nil || len(vectors.Vectors) != 2 || vectors.Vectors[0][0] != 1 || vectors.Vectors[1][1] != 1 || vectors.Usage == nil || vectors.Usage.TotalTokens != 4 {
		t.Fatalf("TS embedding: %+v err=%v", vectors, err)
	}

	// Real incremental SSE over HTTP: the upstream server cannot finish until
	// the consumer observes the first emitted delta.
	streamReq := core.ChatRequest{
		Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-stream"}},
		Tools:    []core.Tool{tool},
	}
	var parts []string
	streamed, err := engine.Models.Provider(modelservice.WorkloadDialogue, 2*time.Second).Stream(t.Context(), streamReq, func(_ context.Context, text string) error {
		parts = append(parts, text)
		if len(parts) == 1 {
			close(ts.streamStart)
		}
		return nil
	})
	if err != nil || streamed == nil || streamed.Message.Content != "一二" ||
		len(parts) != 2 || parts[0] != "一" || parts[1] != "二" {
		t.Fatalf("TS incremental stream: response=%+v parts=%v err=%v", streamed, parts, err)
	}
	if len(streamed.Message.ToolCalls) != 1 || streamed.Message.ToolCalls[0].ID != "s-call" ||
		streamed.Message.ToolCalls[0].Function.Name != "stream_tool" || streamed.Message.ToolCalls[0].Function.Arguments != `{"a":"ok"}` ||
		streamed.Usage == nil || streamed.Usage.TotalTokens != 7 || streamed.Usage.CachedPromptTokens == nil || *streamed.Usage.CachedPromptTokens != 0 {
		t.Fatalf("TS streamed tool/usage: %+v", streamed)
	}

	// Count only successful responses once, including both providers.
	assertUsage := func(officialRestored bool) {
		t.Helper()
		snapshot, err := engine.TokenUsage.Snapshot(t.Context())
		if err != nil || snapshot.Incomplete {
			t.Fatalf("incomplete usage: %v", err)
		}
		want := map[string][2]int64{"dialogue": {5, 25}, "subagent": {2, 12}, "embedding": {1, 4}}
		if officialRestored {
			want["dialogue"] = [2]int64{6, 28}
		}
		for _, row := range snapshot.Modules {
			if pair, ok := want[row.Module]; ok {
				if row.Requests != pair[0] || row.Total.Value != pair[1] {
					t.Errorf("usage row %+v, want %v", row, pair)
				}
				delete(want, row.Module)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing usage: %v", want)
		}
	}
	assertUsage(false)
	beforeInvalid := ts.calls.Load()
	if out, err := engine.Models.Dialogue(time.Second).Chat(t.Context(), core.ChatRequest{UsageModule: "invalid"}); out != nil || !errors.Is(err, pluginlife.ErrOperation) || ts.calls.Load() != beforeInvalid {
		t.Fatalf("invalid usage reached upstream: %v", err)
	}

	// Caller cancellation closes the real upstream request and rejects output.
	cancelCtx, cancel := context.WithCancel(t.Context())
	seen := make(chan struct{})
	cancelDone := make(chan error, 1)
	go func() {
		out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, 5*time.Second).Stream(cancelCtx,
			core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-cancel"}}, Tools: []core.Tool{tool}},
			func(call context.Context, _ string) error {
				close(seen)
				return call.Err()
			})
		if out != nil {
			cancelDone <- fmt.Errorf("returned response after cancellation: %+v", out)
			return
		}
		cancelDone <- callErr
	}()
	select {
	case <-seen:
	case <-time.After(3 * time.Second):
		t.Fatal("TS stream never emitted cancellation probe")
	}
	cancel()
	select {
	case err := <-cancelDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("TS canceled stream error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("TS stream did not finish after caller cancellation")
	}
	select {
	case <-ts.cancelDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream HTTP request did not observe cancellation")
	}

	// Disable while a stream is in flight: the old generation is retired,
	// dependency consumers wait and no late response survives.
	disableSeen := make(chan struct{})
	disableDone := make(chan error, 1)
	go func() {
		out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, 5*time.Second).Stream(t.Context(),
			core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-disable-stream"}}, Tools: []core.Tool{tool}},
			func(_ context.Context, _ string) error {
				close(disableSeen)
				return nil
			})
		if out != nil {
			disableDone <- fmt.Errorf("returned response from retired generation: %+v", out)
			return
		}
		disableDone <- callErr
	}()
	select {
	case <-disableSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("TS disable stream never started")
	}
	disabled := make(chan error, 1)
	go func() { disabled <- graph.Disable(modelFixturePluginID) }()
	select {
	case err := <-disabled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("disabling TS provider did not reclaim the in-flight stream")
	}
	if err := <-disableDone; !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("retired TS stream error: %v", err)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
	if out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req); out != nil || !errors.Is(callErr, pluginlife.ErrRetired) {
		t.Fatalf("retired TS consumer call: result=%v err=%v", out != nil, callErr)
	}

	// A successor generation cannot deliver a late success after retirement.
	if err := graph.Enable(t.Context(), modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	reenabled := adapterWaitState(t, graph, modelFixturePluginID, pluginlife.Active)
	if reenabled.Generation <= tsStatus.Generation {
		t.Fatalf("TS generation was reused: %+v", reenabled)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	lateResult := make(chan *core.ChatResponse, 1)
	lateErr := make(chan error, 1)
	go func() {
		out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, 5*time.Second).Chat(t.Context(),
			core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-late"}}})
		lateResult <- out
		lateErr <- callErr
	}()
	select {
	case <-ts.lateArrived:
	case <-time.After(3 * time.Second):
		t.Fatal("late-response TS request never reached upstream")
	}
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	if out := <-lateResult; out != nil {
		t.Fatalf("retired TS request returned a response: %+v", out)
	}
	if err := <-lateErr; !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("retired TS request error: %v", err)
	}
	close(ts.lateRelease)
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
	if out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req); out != nil || !errors.Is(callErr, pluginlife.ErrRetired) {
		t.Fatalf("late-response successor call: result=%v err=%v", out != nil, callErr)
	}

	assertUsage(false)
	// Restore the official provider: existing consumers recover without code
	// changes and the original official credential/configuration is intact.
	if err := graph.Enable(t.Context(), modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	service, ok = graph.ServiceStatus(modelservice.Name)
	if !ok || service.ProviderID != modelrouter.PluginID {
		t.Fatalf("restored official service: %+v %t", service, ok)
	}
	reply, err = engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req)
	if err != nil || reply == nil || reply.Message.Content != "official-reply" || official.calls.Load() != officialBefore+1 {
		t.Fatalf("official recovery call: reply=%+v err=%v calls=%d", reply, err, official.calls.Load()-officialBefore)
	}
	assertUsage(true)
	select {
	case <-ts.disableDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream HTTP request did not observe provider retirement")
	}
	if ts.serverSeen.Load() != 2 {
		t.Fatalf("upstream cancellation count = %d, want 2", ts.serverSeen.Load())
	}
}
