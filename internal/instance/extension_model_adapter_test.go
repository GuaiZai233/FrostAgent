//go:build plugins

package instance

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

const (
	modelFixturePluginID    = "fixture-ts-model"
	modelFixtureArtifact    = "extension-model"
	modelFixtureOfficialID  = "fixture-official-endpoint"
	modelFixtureOfficialMD  = "official-model"
	modelFixtureOfficialKey = "synthetic-official-key"
	modelFixtureTSModel     = "ts-model"
	modelFixtureTSKey       = "synthetic-ts-key"
)

var (
	modelFixtureCapabilities = []string{"model.config", "network.http", "model.emit"}
	modelFixtureOperations   = []string{"snapshot", "resolve", "chat", "stream", "embed"}
)

type modelPrivateContextKey struct{}

type modelHTTPConfig struct {
	endpoint string
	apiKey   string
	model    string
}

type modelHTTPStream struct {
	owner  pluginpoc.CapabilityIdentity
	token  string
	cancel context.CancelFunc
	body   io.ReadCloser
	reader *bufio.Reader
}

type modelEmitEntry struct {
	identity pluginpoc.CapabilityIdentity
	emit     func(context.Context, string) error
}

// modelCapabilityHandler is the test host for the controlled TypeScript model
// fixture. It grants only a plugin's own configuration, same-origin HTTP to
// that configured endpoint, and stream tokens bound to the live generation.
type modelCapabilityHandler struct {
	expected pluginpoc.CapabilityIdentity

	mu       sync.Mutex
	config   modelHTTPConfig
	streams  map[string]*modelHTTPStream
	emits    map[string]modelEmitEntry
	released map[pluginpoc.CapabilityIdentity]bool
	emitted  []string
	foreign  atomic.Bool
}

func newModelCapabilityHandler(t *testing.T, expected pluginpoc.CapabilityIdentity, endpoint, apiKey, model string) *modelCapabilityHandler {
	t.Helper()
	h := &modelCapabilityHandler{
		expected: expected,
		config:   modelHTTPConfig{endpoint: strings.TrimRight(endpoint, "/"), apiKey: apiKey, model: model},
		streams:  make(map[string]*modelHTTPStream),
		emits:    make(map[string]modelEmitEntry),
		released: make(map[pluginpoc.CapabilityIdentity]bool),
	}
	return h
}

func (h *modelCapabilityHandler) setConfig(endpoint, apiKey, model string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.config = modelHTTPConfig{endpoint: strings.TrimRight(endpoint, "/"), apiKey: apiKey, model: model}
}

func (h *modelCapabilityHandler) ownsIdentity(identity pluginpoc.CapabilityIdentity) bool {
	if h == nil || identity.Generation == 0 {
		return false
	}
	return identity.Instance == h.expected.Instance &&
		identity.PluginID == h.expected.PluginID &&
		identity.ArtifactID == h.expected.ArtifactID &&
		identity.ArtifactDigest == h.expected.ArtifactDigest
}

func (h *modelCapabilityHandler) checkPrivateContext(ctx context.Context) {
	if _, ok := llm.RunContextFromContext(ctx); ok {
		h.foreign.Store(true)
	}
	if runtimescope.FromContext(ctx) != nil {
		h.foreign.Store(true)
	}
	if ctx.Value(modelPrivateContextKey{}) != nil {
		h.foreign.Store(true)
	}
}

func modelRandomID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func modelDecodeStrict(raw string, output any) bool {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return false
	}
	var extra any
	return decoder.Decode(&extra) == io.EOF
}

func modelEncode(input any) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (h *modelCapabilityHandler) Call(ctx context.Context, request pluginpoc.CapabilityRequest) (string, error) {
	scope, ok := pluginpoc.CapabilityScopeFromContext(ctx)
	if !ok || !h.ownsIdentity(scope.Identity) {
		return "", pluginpoc.ErrDenied
	}
	h.checkPrivateContext(ctx)
	switch request.Capability {
	case "model.config":
		if request.Operation != "get" {
			return "", pluginpoc.ErrDenied
		}
		var empty struct{}
		if !modelDecodeStrict(request.Input, &empty) {
			return "", pluginpoc.ErrInvalid
		}
		h.mu.Lock()
		cfg := h.config
		h.mu.Unlock()
		output, err := modelEncode(map[string]string{
			"endpoint": cfg.endpoint, "api_key": cfg.apiKey, "model": cfg.model,
		})
		if err != nil {
			return "", pluginpoc.ErrRuntime
		}
		return output, nil
	case "network.http":
		return h.callHTTP(ctx, scope, request)
	case "model.emit":
		if request.Operation != "emit" {
			return "", pluginpoc.ErrDenied
		}
		return h.callEmit(ctx, scope, request)
	default:
		return "", pluginpoc.ErrDenied
	}
}

func (h *modelCapabilityHandler) callHTTP(ctx context.Context, scope pluginpoc.CapabilityScope, request pluginpoc.CapabilityRequest) (string, error) {
	switch request.Operation {
	case "request", "open":
		var input struct {
			Method      string            `json:"method"`
			URL         string            `json:"url"`
			Headers     map[string]string `json:"headers"`
			Body        string            `json:"body"`
			StreamToken string            `json:"stream_token,omitempty"`
		}
		if !modelDecodeStrict(request.Input, &input) || !modelValidMethod(input.Method) || len(input.Body) > 4096 {
			return "", pluginpoc.ErrInvalid
		}
		target, err := h.allowedURL(input.URL)
		if err != nil {
			return "", pluginpoc.ErrDenied
		}
		headers, err := modelValidHeaders(input.Headers)
		if err != nil {
			return "", pluginpoc.ErrDenied
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		if request.Operation == "request" {
			req, err := http.NewRequestWithContext(ctx, input.Method, target, strings.NewReader(input.Body))
			if err != nil {
				return "", pluginpoc.ErrInvalid
			}
			req.Header = headers
			response, err := client.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return "", pluginpoc.ErrRuntime
			}
			defer response.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(response.Body, 3001))
			if err != nil || len(raw) > 3000 {
				return "", pluginpoc.ErrQuota
			}
			output, err := modelEncode(map[string]any{"status": response.StatusCode, "body": string(raw)})
			if err != nil || len(output) > 4096 {
				return "", pluginpoc.ErrQuota
			}
			return output, nil
		}
		streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, err := http.NewRequestWithContext(streamCtx, input.Method, target, strings.NewReader(input.Body))
		if err != nil {
			cancel()
			return "", pluginpoc.ErrInvalid
		}
		req.Header = headers
		response, err := client.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", pluginpoc.ErrRuntime
		}
		if ctx.Err() != nil {
			_ = response.Body.Close()
			cancel()
			return "", ctx.Err()
		}
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 3000))
			_ = response.Body.Close()
			cancel()
			output, _ := modelEncode(map[string]any{"id": "", "status": response.StatusCode})
			return output, nil
		}
		id, err := modelRandomID()
		if err != nil {
			_ = response.Body.Close()
			cancel()
			return "", pluginpoc.ErrRuntime
		}
		h.mu.Lock()
		if h.released[scope.Identity] {
			h.mu.Unlock()
			_ = response.Body.Close()
			cancel()
			return "", pluginpoc.ErrDenied
		}
		if input.StreamToken != "" {
			entry, ok := h.emits[input.StreamToken]
			if !ok || entry.identity != scope.Identity {
				h.mu.Unlock()
				_ = response.Body.Close()
				cancel()
				return "", pluginpoc.ErrDenied
			}
		}
		if len(h.streams) >= 8 {
			h.mu.Unlock()
			_ = response.Body.Close()
			cancel()
			return "", pluginpoc.ErrQuota
		}
		h.streams[id] = &modelHTTPStream{
			owner: scope.Identity, token: input.StreamToken, cancel: cancel, body: response.Body, reader: bufio.NewReader(response.Body),
		}
		h.mu.Unlock()
		output, err := modelEncode(map[string]any{"id": id, "status": response.StatusCode})
		if err != nil {
			h.removeStream(id, scope.Identity)
			return "", pluginpoc.ErrRuntime
		}
		return output, nil
	case "read":
		var input struct {
			ID string `json:"id"`
		}
		if !modelDecodeStrict(request.Input, &input) || input.ID == "" {
			return "", pluginpoc.ErrInvalid
		}
		h.mu.Lock()
		stream := h.streams[input.ID]
		if stream != nil && stream.owner != scope.Identity {
			h.mu.Unlock()
			return "", pluginpoc.ErrDenied
		}
		h.mu.Unlock()
		if stream == nil {
			return "", pluginpoc.ErrDenied
		}
		stop := context.AfterFunc(ctx, stream.cancel)
		line, readErr := stream.reader.ReadString('\n')
		stop()
		if ctx.Err() != nil {
			h.removeStream(input.ID, scope.Identity)
			return "", ctx.Err()
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if line != "" {
					if len(line) > 2048 {
						h.removeStream(input.ID, scope.Identity)
						return "", pluginpoc.ErrQuota
					}
					output, _ := modelEncode(map[string]any{"line": line, "done": false})
					return output, nil
				}
				h.removeStream(input.ID, scope.Identity)
				output, _ := modelEncode(map[string]any{"line": "", "done": true})
				return output, nil
			}
			h.removeStream(input.ID, scope.Identity)
			return "", pluginpoc.ErrRuntime
		}
		if len(line) > 2048 {
			h.removeStream(input.ID, scope.Identity)
			return "", pluginpoc.ErrQuota
		}
		output, err := modelEncode(map[string]any{"line": line, "done": false})
		if err != nil || len(output) > 4096 {
			h.removeStream(input.ID, scope.Identity)
			return "", pluginpoc.ErrQuota
		}
		return output, nil
	case "close":
		var input struct {
			ID string `json:"id"`
		}
		if !modelDecodeStrict(request.Input, &input) {
			return "", pluginpoc.ErrInvalid
		}
		closed := false
		if input.ID != "" {
			h.mu.Lock()
			stream := h.streams[input.ID]
			if stream != nil && stream.owner != scope.Identity {
				h.mu.Unlock()
				return "", pluginpoc.ErrDenied
			}
			h.mu.Unlock()
			if stream != nil {
				closed = h.removeStream(input.ID, scope.Identity)
			}
		}
		output, _ := modelEncode(map[string]any{"closed": closed})
		return output, nil
	default:
		return "", pluginpoc.ErrDenied
	}
}

func (h *modelCapabilityHandler) allowedURL(raw string) (string, error) {
	h.mu.Lock()
	endpoint := h.config.endpoint
	h.mu.Unlock()
	base, err := url.Parse(endpoint)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", pluginpoc.ErrDenied
	}
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != base.Scheme || target.Host != base.Host ||
		target.User != nil || target.Opaque != "" {
		return "", pluginpoc.ErrDenied
	}
	basePath := strings.TrimSuffix(base.Path, "/")
	if basePath != "" && target.Path != basePath && !strings.HasPrefix(target.Path, basePath+"/") {
		return "", pluginpoc.ErrDenied
	}
	if target.Path == "" || !strings.HasPrefix(target.Path, "/") {
		return "", pluginpoc.ErrDenied
	}
	return target.String(), nil
}

func modelValidMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead:
		return true
	default:
		return false
	}
}

func modelValidHeaders(input map[string]string) (http.Header, error) {
	headers := make(http.Header, len(input))
	for name, value := range input {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\r\n:") {
			return nil, errors.New("invalid header name")
		}
		switch strings.ToLower(name) {
		case "host", "connection", "content-length", "transfer-encoding", "upgrade", "trailer", "te", "proxy-connection":
			return nil, errors.New("forbidden header")
		}
		if strings.ContainsAny(value, "\r\n") || len(value) > 1024 {
			return nil, errors.New("invalid header value")
		}
		headers.Set(name, value)
	}
	return headers, nil
}

func (h *modelCapabilityHandler) removeStream(id string, owner pluginpoc.CapabilityIdentity) bool {
	h.mu.Lock()
	stream := h.streams[id]
	if stream == nil || stream.owner != owner {
		h.mu.Unlock()
		return false
	}
	delete(h.streams, id)
	h.mu.Unlock()
	stream.cancel()
	_ = stream.body.Close()
	return true
}

func (h *modelCapabilityHandler) IssueEmit(identity pluginpoc.CapabilityIdentity, emit func(context.Context, string) error) (string, func(), error) {
	if !h.ownsIdentity(identity) || emit == nil {
		return "", nil, pluginpoc.ErrDenied
	}
	token, err := modelRandomID()
	if err != nil {
		return "", nil, pluginpoc.ErrRuntime
	}
	h.mu.Lock()
	if h.released[identity] {
		h.mu.Unlock()
		return "", nil, pluginpoc.ErrDenied
	}
	h.emits[token] = modelEmitEntry{identity: identity, emit: emit}
	h.mu.Unlock()
	var once sync.Once
	return token, func() {
		once.Do(func() {
			var streams []*modelHTTPStream
			h.mu.Lock()
			delete(h.emits, token)
			for id, stream := range h.streams {
				if stream.owner == identity && stream.token == token {
					delete(h.streams, id)
					streams = append(streams, stream)
				}
			}
			h.mu.Unlock()
			for _, stream := range streams {
				stream.cancel()
				_ = stream.body.Close()
			}
		})
	}, nil
}

func (h *modelCapabilityHandler) callEmit(ctx context.Context, scope pluginpoc.CapabilityScope, request pluginpoc.CapabilityRequest) (string, error) {
	var input struct {
		Token string `json:"token"`
		Text  string `json:"text"`
	}
	if !modelDecodeStrict(request.Input, &input) || input.Token == "" {
		return "", pluginpoc.ErrInvalid
	}
	h.mu.Lock()
	entry, ok := h.emits[input.Token]
	h.mu.Unlock()
	if !ok || entry.identity != scope.Identity {
		return "", pluginpoc.ErrDenied
	}
	if err := entry.emit(ctx, input.Text); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", pluginpoc.ErrDenied
	}
	h.mu.Lock()
	h.emitted = append(h.emitted, input.Text)
	h.mu.Unlock()
	return "{}", nil
}

// ReleaseCapability closes every open HTTP stream and emit token owned by the
// revoked generation. Successor generations have different identities and
// remain untouched.
func (h *modelCapabilityHandler) ReleaseCapability(identity pluginpoc.CapabilityIdentity) {
	h.mu.Lock()
	h.released[identity] = true
	var streams []*modelHTTPStream
	for id, stream := range h.streams {
		if stream.owner == identity {
			delete(h.streams, id)
			streams = append(streams, stream)
		}
	}
	for token, entry := range h.emits {
		if entry.identity == identity {
			delete(h.emits, token)
		}
	}
	h.mu.Unlock()
	for _, stream := range streams {
		stream.cancel()
		_ = stream.body.Close()
	}
}

func (h *modelCapabilityHandler) emittedTexts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.emitted...)
}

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

func seedInstanceOfficialCatalog(t *testing.T, m *Manager, instanceID, baseURL string) {
	t.Helper()
	shared := modelrouter.NewSQL(m.db, "")
	cfg := shared.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{
		ID: modelFixtureOfficialID, DisplayName: "Official endpoint", BaseURL: baseURL + "/v1", Enabled: true,
	}}
	cfg.Models = []modelrouter.Model{{
		ID: "official-model-entry", DisplayName: "Official model", EndpointID: modelFixtureOfficialID,
		UpstreamModel: modelFixtureOfficialMD, Enabled: true, Capabilities: []string{"text", "tools", "vision"},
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
		rcfg.GlobalBindings[workload] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "official-model-entry"}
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
	streamDone  chan struct{}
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
		streamDone:  make(chan struct{}),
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
				if last.Role == "tool" && last.ToolCallID == "ts-call-1" && mode == "ts-tool-result" {
					mode = "ts-tool-done"
				}
			}
			if request.Stream {
				mock.serveStream(w, r, mode, request.Tools)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "ts-late":
				close(mock.lateArrived)
				<-mock.lateRelease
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
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"stream-default"}}]}`+"\n\ndata: [DONE]\n\n")
		flush()
	}
}

func modelFixtureDefinition(t *testing.T, rt *Runtime, graph *pluginlife.Manager, handler *modelCapabilityHandler, pluginID string) pluginpoc.ControlledScript {
	t.Helper()
	script := adapterLoadFixture(t, modelFixtureArtifact)
	identity := pluginpoc.ExtensionIdentity{
		Instance: rt.Engine.InstanceID, PluginID: pluginID,
		ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
	}
	handler.expected = pluginpoc.CapabilityIdentity{
		Instance: identity.Instance, PluginID: identity.PluginID,
		ArtifactID: identity.ArtifactID, ArtifactDigest: identity.ArtifactDigest,
	}
	gate := pluginpoc.NewCapabilityGate(handler)
	def, err := NewControlledModelDefinition(ModelExtensionAdapterConfig{
		Runtime:             rt,
		Gate:                gate,
		Emits:               handler,
		Identity:            identity,
		Spec:                modelExtensionSpec(),
		Script:              script,
		GrantedCapabilities: append([]string(nil), modelFixtureCapabilities...),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, pluginID, pluginlife.Active)
	return script
}

func TestModelExtensionCapabilityScopeAndOriginBoundaries(t *testing.T) {
	tsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+modelFixtureTSKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer tsServer.Close()
	officialCalls := atomic.Int32{}
	officialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		officialCalls.Add(1)
		http.Error(w, "must not be reached", http.StatusInternalServerError)
	}))
	defer officialServer.Close()

	expected := pluginpoc.CapabilityIdentity{
		Instance: "synthetic-instance", PluginID: modelFixturePluginID,
		ArtifactID: modelFixtureArtifact, ArtifactDigest: "digest-fixture",
	}
	handler := newModelCapabilityHandler(t, expected, tsServer.URL, modelFixtureTSKey, modelFixtureTSModel)
	gate := pluginpoc.NewCapabilityGate(handler)
	identity := expected
	identity.Generation = 1
	access, err := gate.Issue(identity, modelFixtureCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), modelPrivateContextKey{}, "private")
	ctx = llm.WithRunContext(ctx, llm.RunContext{SessionID: "private-session"})
	configOut, err := access.CallRaw(ctx, "model.config", "get", "{}")
	if err != nil || !strings.Contains(configOut, modelFixtureTSKey) || handler.foreign.Load() {
		t.Fatalf("own config capability: %q err=%v foreign=%v", configOut, err, handler.foreign.Load())
	}
	allowed, err := access.CallRaw(context.Background(), "network.http", "request", `{"method":"POST","url":"`+tsServer.URL+`/v1/chat/completions","headers":{"Authorization":"Bearer `+modelFixtureTSKey+`"},"body":"{}"}`)
	if err != nil || !strings.Contains(allowed, `"status":200`) {
		t.Fatalf("same-origin network request: %q err=%v", allowed, err)
	}
	blocked, err := access.CallRaw(context.Background(), "network.http", "request", `{"method":"POST","url":"`+officialServer.URL+`/v1/chat/completions","headers":{"Authorization":"Bearer `+modelFixtureOfficialKey+`"},"body":"{}"}`)
	if !errors.Is(err, pluginpoc.ErrDenied) || blocked != "" || officialCalls.Load() != 0 {
		t.Fatalf("cross-origin request: %q err=%v calls=%d", blocked, err, officialCalls.Load())
	}
	foreign := identity
	foreign.PluginID = "foreign-plugin"
	foreignAccess, err := gate.Issue(foreign, modelFixtureCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := foreignAccess.CallRaw(context.Background(), "model.config", "get", "{}"); !errors.Is(err, pluginpoc.ErrDenied) || out != "" {
		t.Fatalf("foreign identity config: %q err=%v", out, err)
	}
	token, release, err := handler.IssueEmit(identity, func(_ context.Context, text string) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if out, err := access.CallRaw(context.Background(), "model.emit", "emit", `{"token":"`+token+`","text":"ok"}`); err != nil || out != "{}" {
		t.Fatalf("own emit: %q err=%v", out, err)
	}
	before := len(handler.emittedTexts())
	if out, err := foreignAccess.CallRaw(context.Background(), "model.emit", "emit", `{"token":"`+token+`","text":"cross"}`); !errors.Is(err, pluginpoc.ErrDenied) || out != "" || len(handler.emittedTexts()) != before {
		t.Fatalf("foreign emit: %q err=%v emitted=%v", out, err, handler.emittedTexts())
	}
	release()
	if out, err := access.CallRaw(context.Background(), "model.emit", "emit", `{"token":"`+token+`","text":"late"}`); !errors.Is(err, pluginpoc.ErrDenied) || out != "" {
		t.Fatalf("released emit token: %q err=%v", out, err)
	}
	access.Revoke()
	if out, err := access.CallRaw(context.Background(), "model.config", "get", "{}"); !errors.Is(err, pluginpoc.ErrDenied) || out != "" {
		t.Fatalf("revoked grant: %q err=%v", out, err)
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
	handler := newModelCapabilityHandler(t, pluginpoc.CapabilityIdentity{}, ts.server.URL, modelFixtureTSKey, modelFixtureTSModel)
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
	if out, callErr := engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req); out != nil || !errors.Is(callErr, pluginlife.ErrRetired) {
		t.Fatalf("missing model provider call: result=%v err=%v", out != nil, callErr)
	}
	officialBefore := official.calls.Load()
	modelFixtureDefinition(t, rt, graph, handler, modelFixturePluginID)
	tsStatus := adapterWaitState(t, graph, modelFixturePluginID, pluginlife.Active)
	recovered := adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	if recovered.Generation == consumerStatus.Generation {
		t.Fatalf("consumer generation was reused: %+v", recovered)
	}
	service, ok = graph.ServiceStatus(modelservice.Name)
	if !ok || service.ProviderID != modelFixturePluginID || service.Generation != tsStatus.Generation || len(service.Operations) != len(modelFixtureOperations) {
		t.Fatalf("TS model service: %+v %t", service, ok)
	}
	reply, err = engine.Models.Provider(modelservice.WorkloadDialogue, time.Second).Chat(t.Context(), req)
	if err != nil || reply == nil || reply.Message.Content != "ts-reply" || official.calls.Load() != officialBefore || ts.calls.Load() != 1 {
		t.Fatalf("TS replacement call: reply=%+v err=%v official=%d ts=%d", reply, err, official.calls.Load()-officialBefore, ts.calls.Load())
	}
	if handler.foreign.Load() {
		t.Fatal("host private context crossed into the model fixture capability")
	}

	// The TypeScript plugin's own credential can rotate without touching the
	// official catalog or its independently stored secret.
	rotated := "synthetic-ts-rotated-key"
	handler.setConfig(ts.server.URL, rotated, modelFixtureTSModel)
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
	if err != nil || target.EmbeddingFingerprint != "ts-extension-embedding-v1" || target.UpstreamModel != modelFixtureTSModel {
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
	select {
	case <-ts.disableDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream HTTP request did not observe provider retirement")
	}
	if ts.serverSeen.Load() != 2 {
		t.Fatalf("upstream cancellation count = %d, want 2", ts.serverSeen.Load())
	}
}
