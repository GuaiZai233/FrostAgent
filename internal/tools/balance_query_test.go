package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func installBalanceQuery(t *testing.T, engine *llm.Engine, get func(string) string, routers ...*modelrouter.Manager) Tool {
	t.Helper()
	registry := new(toolruntime.Registry)
	if err := engine.InstallToolsInto(registry, nil, nil); err != nil {
		t.Fatal(err)
	}
	graph := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
	})
	if len(routers) > 0 {
		if err := graph.Register(t.Context(), modeltest.Definition(routers[0], nil), true); err != nil {
			t.Fatal(err)
		}
	}
	provider, consumer, view := BalancePlugins("1", get, fixtureNativeHost(engine, registry))
	engine.ToolRegistry[view.Name()] = view
	for _, def := range []pluginlife.Definition{provider, consumer} {
		if err := graph.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	return view.(Tool)
}

func balanceRouter(t *testing.T, url string) *modelrouter.Manager {
	t.Helper()
	router := modelrouter.New(filepath.Join(t.TempDir(), "router.json"))
	cfg := router.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{ID: "fixture-provider", DisplayName: "Fixture", BaseURL: url, Enabled: true}}
	if err := router.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	return router
}

func publishBalanceKey(t *testing.T, router *modelrouter.Manager, key string) {
	t.Helper()
	if _, err := router.SetDraftEndpointSecret("fixture-provider", key); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatal(err)
	}
}

func TestBalanceQueryHasNoModelControlledRequestParameters(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic-tool-secret" {
			t.Error("credential missing at request boundary")
		}
		_, _ = io.WriteString(w, `{"balance":42}`)
	}))
	defer server.Close()
	cfg := balancequery.Config{Curl: "curl " + server.URL + " -H 'Authorization: Bearer {{API_KEY}}'", APIKey: "synthetic-tool-secret"}
	raw, _ := json.Marshal(cfg)
	tool := installBalanceQuery(t, &llm.Engine{}, func(string) string { return string(raw) })
	if !tool.IsEnabled() {
		t.Fatal("configured tool unavailable")
	}
	schema, _ := json.Marshal(tool.Parameters())
	if strings.Contains(string(schema), cfg.APIKey) || strings.Contains(string(schema), server.URL) || string(schema) == "null" {
		t.Fatal("request material leaked into tool schema")
	}
	for _, args := range []string{`{"url":"http://other.invalid"}`, `{"api_key":"attempt"}`, `null`, `[]`, `invalid`} {
		if _, err := tool.Execute(args); err == nil {
			t.Errorf("model controlled request accepted: %s", args)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid arguments contacted endpoint")
	}
	if out, err := tool.Execute("{}"); err != nil || out != `{"balance":42}` || calls.Load() != 1 {
		t.Fatalf("query failed: %q %v", out, err)
	}
	if installBalanceQuery(t, &llm.Engine{}, nil).IsEnabled() {
		t.Fatal("unconfigured tool advertised to model")
	}
}

type balanceModelProvider struct {
	t             *testing.T
	rounds        int
	key, endpoint string
}

func (p *balanceModelProvider) Chat(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	p.rounds++
	wire, _ := json.Marshal(req)
	if strings.Contains(string(wire), p.key) || strings.Contains(string(wire), p.endpoint) {
		p.t.Fatal("model request exposed balance credentials or endpoint")
	}
	if p.rounds == 1 {
		if len(req.Tools) != 1 || req.Tools[0].Name != balancequery.ToolName {
			p.t.Fatal("balance tool was not published to the model")
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "balance-fixture-call", Type: "function", Function: core.ToolCallFunction{Name: balancequery.ToolName, Arguments: "{}"}}}}}, nil
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != core.RoleTool || last.Content != `{"balance":42}` {
		p.t.Fatal("model did not receive raw balance result")
	}
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "checked"}}, nil
}

func TestBalanceQueryModelRoundTripNeverExposesRequestMaterial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"balance":42}`) }))
	defer server.Close()
	const key = "synthetic-model-boundary-key"
	cfg := balancequery.Config{Curl: "curl " + server.URL + " -H 'Authorization: Bearer {{API_KEY}}'", ProviderID: "fixture-provider"}
	raw, _ := json.Marshal(cfg)
	scope := newTestScope(t, map[string]string{balancequery.ConfigKey: string(raw)})
	t.Cleanup(scope.Cancel)
	router := balanceRouter(t, server.URL)
	draft := router.Draft()
	draft.Models = []modelrouter.Model{{ID: "dialogue", DisplayName: "Dialogue", EndpointID: "fixture-provider", UpstreamModel: "fixture-model", Enabled: true}}
	draft.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "dialogue"}
	if err := router.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	publishBalanceKey(t, router, key)
	provider := &balanceModelProvider{t: t, key: key, endpoint: server.URL}
	engine := &llm.Engine{Scope: scope, MaxIterations: 2, Provider: provider, Models: modeltest.Client(t, router)}
	installBalanceQuery(t, engine, scope.Config.Get, router)
	if got := engine.Run("query synthetic balance"); got != "checked" || provider.rounds != 2 {
		t.Fatalf("roundtrip failed: %q, rounds=%d", got, provider.rounds)
	}
}

func TestBalanceQueryUsesCurrentProviderKeyAndFailsClosed(t *testing.T) {
	var key atomic.Value
	var echo atomic.Bool
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key.Load().(string) {
			t.Error("query did not use the current provider credential")
		}
		if echo.Load() {
			_, _ = io.WriteString(w, key.Load().(string))
		} else {
			_, _ = io.WriteString(w, `{"balance":42}`)
		}
	}))
	defer server.Close()
	raw, _ := json.Marshal(balancequery.Config{Curl: "curl " + server.URL + " -H 'Authorization: Bearer {{API_KEY}}'", ProviderID: "fixture-provider"})
	get := func(string) string { return string(raw) }
	router := balanceRouter(t, server.URL)
	tool := installBalanceQuery(t, &llm.Engine{}, get, router)
	if tool.IsEnabled() {
		t.Fatal("unpublished provider was advertised")
	}
	for _, current := range []string{"synthetic-first-provider-key", "synthetic-rotated-provider-key"} {
		key.Store(current)
		publishBalanceKey(t, router, current)
		if !tool.IsEnabled() {
			t.Fatal("available provider was not advertised")
		}
		if result, err := tool.Execute("{}"); err != nil || result != `{"balance":42}` {
			t.Fatalf("query failed: %q, %v", result, err)
		}
	}
	echo.Store(true)
	if result, err := tool.Execute("{}"); err == nil || result != "" || strings.Contains(err.Error(), key.Load().(string)) {
		t.Fatal("provider credential echo crossed the model boundary")
	}
	draft := router.Draft()
	draft.Endpoints[0].Enabled = false
	if err := router.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	if tool.IsEnabled() || installBalanceQuery(t, &llm.Engine{}, get).IsEnabled() {
		t.Fatal("unavailable provider was advertised")
	}
	if result, err := tool.Execute("{}"); err == nil || result != "" || strings.Contains(err.Error(), key.Load().(string)) {
		t.Fatal("unavailable provider did not fail without exposing backend details")
	}
	if calls.Load() != before {
		t.Fatal("unavailable provider contacted the query endpoint")
	}
}
