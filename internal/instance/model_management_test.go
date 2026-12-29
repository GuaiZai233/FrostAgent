package instance

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestModelManagementBackupRetainsPluginIntent(t *testing.T) {
	checkModelPluginIntent(t, testManager(t))
}

func TestPostgresModelManagementBackupRetainsPluginIntent(t *testing.T) {
	checkModelPluginIntent(t, postgresRestoreManager(t))
}

func checkModelPluginIntent(t *testing.T, m *Manager) {
	t.Helper()
	for _, id := range []string{modelrouter.PluginID, "model-consumers"} {
		t.Run(id, func(t *testing.T) {
			source := create(t, m, "backup-"+id)
			if err := m.Enable(source.ID, true); err != nil {
				t.Fatal(err)
			}
			if err := nativeInstanceGraph(t, m, source.ID).Disable("cache"); err != nil {
				t.Fatal(err)
			}
			if err := m.Restart(source.ID); err != nil {
				t.Fatal(err)
			}
			// A reader that knows only the previously written plugin must still
			// be able to load the instance until a new switch is explicitly used.
			previous, err := loadNativePluginIntents(t.Context(), m.db, source.ID, []string{"cache"})
			if err != nil || previous["cache"] {
				t.Fatalf("loading defaults changed existing intent: %v %v", previous, err)
			}
			graph := nativeInstanceGraph(t, m, source.ID)
			if s, ok := graph.Status(id); !ok || s.State != pluginlife.Active || !s.Enabled {
				t.Fatalf("missing model intent did not default to active: %+v", s)
			}
			if err := graph.Disable(id); err != nil {
				t.Fatal(err)
			}
			if err := m.Restart(source.ID); err != nil {
				t.Fatal(err)
			}
			if s, ok := nativeInstanceGraph(t, m, source.ID).Status(id); !ok || s.State != pluginlife.Disabled || s.Enabled {
				t.Fatalf("disabled intent lost on restart: %+v", s)
			}
			archive, err := m.InstanceZIP(source.ID)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := m.RestoreInstanceZIP("restored-"+id, archive)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Enable(restored.ID, true); err != nil {
				t.Fatal(err)
			}
			graph = nativeInstanceGraph(t, m, restored.ID)
			if s, ok := graph.Status(id); !ok || s.State != pluginlife.Disabled || s.Enabled {
				t.Fatalf("disabled intent lost on restore: %+v", s)
			}
			if _, available := graph.ServiceStatus("model"); available != (id != modelrouter.PluginID) {
				t.Fatal("restored service availability does not match provider intent")
			}
			if s, ok := graph.Status("model-consumers"); !ok || s.State == pluginlife.Active {
				t.Fatalf("restored consumer active without authorization or dependency: %+v", s)
			}
			if err := graph.Enable(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if s, ok := graph.Status("model-consumers"); !ok || s.State != pluginlife.Active {
				t.Fatalf("consumer did not recover: %+v", s)
			}
			if err := m.Restart(restored.ID); err != nil {
				t.Fatal(err)
			}
			graph = nativeInstanceGraph(t, m, restored.ID)
			if s, ok := graph.Status("cache"); !ok || s.State != pluginlife.Disabled || s.Enabled {
				t.Fatalf("restoring model intent changed another plugin: %+v", s)
			}
			if s, ok := graph.Status(id); !ok || s.State != pluginlife.Active || !s.Enabled {
				t.Fatalf("explicit enable lost on restart: %+v", s)
			}
		})
	}
}

func TestModelManagementColdPreviewCancelsBeforeCatalogRead(t *testing.T) {
	const token = "synthetic-control-token"
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
			info := create(t, m, "cold-preview")
			if err := m.Enable(info.ID, true); err != nil {
				t.Fatal(err)
			}
			// Observe the real handoff without bypassing the handler or releasing
			// the operation lock on behalf of a request that never got admitted.
			rt := m.instances[info.ID].runtime
			inner := rt.Handler
			admitted := make(chan struct{}, 1)
			rt.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := runtimescope.WithOperationRelease(r.Context(), func() {
					runtimescope.ReleaseOperation(r.Context())
					admitted <- struct{}{}
				})
				inner.ServeHTTP(w, r.WithContext(ctx))
			})
			preview := func(ctx context.Context) *httptest.ResponseRecorder {
				path := "/instances/" + info.ID + pbconnect.ModelRouterServiceTestModelProcedure
				body := `{"modelId":"cold"}`
				if shared {
					path, body = pbconnect.ModelRouterServiceListUpstreamModelsProcedure, `{"endpointId":"missing"}`
				}
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Connect-Protocol-Version", "1")
				if shared {
					r.Header.Set("X-Instance-ID", info.ID)
				}
				w := httptest.NewRecorder()
				m.ServeHTTP(w, r)
				return w
			}
			func() {
				m.db.ModelRouterMu.Lock()
				defer m.db.ModelRouterMu.Unlock()
				for _, retire := range []bool{false, true} {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan *httptest.ResponseRecorder, 1)
					go func() { done <- preview(ctx) }()
					select {
					case <-admitted:
					case w := <-done:
						t.Fatalf("preview returned before admission: %d %s", w.Code, w.Body.String())
					case <-time.After(2 * time.Second):
						t.Fatal("cold editor waited for catalog before entering the run")
					}
					if retire {
						w, _ := nativeStatusHTTP(t, m, info.ID, token, http.MethodPost, `{"id":"model-router","action":"disable"}`)
						if w.Code != http.StatusOK {
							t.Fatalf("disable blocked by cold preview: %d", w.Code)
						}
					} else {
						cancel()
					}
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Fatal("canceled preview still waiting for catalog")
					}
				}
			}()
			w, _ := nativeStatusHTTP(t, m, info.ID, token, http.MethodPost, `{"id":"model-router","action":"enable"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("enable: %d", w.Code)
			}
			// An unknown endpoint/model proves the new run reached the SQL view.
			// Use an unredacted preview so a cached cancellation cannot look valid.
			if w := preview(t.Context()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "does not exist") {
				t.Fatalf("retry after cold cancellation: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// Exercise the Web draft and CLI published-catalog paths separately.
func assertModelPreviewsUnavailable(t *testing.T, server *httptest.Server, instanceID, owner, endpointID, modelID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, active := range []bool{false, true} {
		base, hint := server.URL, "官方模型路由器"
		list := connect.NewRequest(&v1.ListUpstreamModelsRequest{EndpointId: endpointID, ActiveOnly: active})
		test := connect.NewRequest(&v1.TestModelRequest{ModelId: modelID, ActiveOnly: active})
		if active {
			hint = "--instance"
			test.Msg.EndpointId = endpointID
			if instanceID != "" {
				base += "/instances/" + instanceID
			}
		} else {
			for _, header := range []http.Header{list.Header(), test.Header()} {
				header.Set("X-FrostAgent-Catalog-Draft", owner)
				if instanceID != "" {
					header.Set("X-Instance-ID", instanceID)
				}
			}
		}
		client := pbconnect.NewModelRouterServiceClient(server.Client(), base)
		models, err := client.ListUpstreamModels(ctx, list)
		if err != nil || len(models.Msg.Models) != 0 || len(models.Msg.ModelDetails) != 0 || !strings.Contains(models.Msg.Error, hint) {
			t.Errorf("expected discovery rejection with %q (activeOnly=%t): %v", hint, active, err)
		}
		result, err := client.TestModel(ctx, test)
		if err != nil || result.Msg.Success || result.Msg.Content != "" || !strings.Contains(result.Msg.Error, hint) {
			t.Errorf("expected test rejection with %q (activeOnly=%t): %v", hint, active, err)
		}
	}
}

func TestModelManagementSelectedCatalogAndBalanceRetireWithProvider(t *testing.T) {
	const token = "synthetic-control-token"
	const owner = "synthetic-editor"
	const publishedKey = "synthetic-published-key"
	const previewKey = "synthetic-preview-key"
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var block atomic.Bool
	var calls atomic.Int32
	arrived, canceled := make(chan struct{}, 1), make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		want := previewKey
		if r.URL.Path == "/balance" || strings.HasPrefix(r.URL.Path, "/published/") {
			want = publishedKey
		}
		if r.Header.Get("Authorization") != "Bearer "+want {
			t.Error("wrong credential scope")
			http.Error(w, "wrong credential", http.StatusForbidden)
			return
		}
		if block.Load() {
			arrived <- struct{}{}
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-time.After(4 * time.Second):
				t.Error("upstream did not observe cancellation")
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			fmt.Fprint(w, `{"data":[{"id":"fixture-model"}]}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture reply"}}]}`)
		case r.URL.Path == "/balance":
			fmt.Fprint(w, `{"balance":42}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	catalog := modelrouter.NewSQL(m.db, "")
	cfg := catalog.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{ID: "shared", DisplayName: "Shared", BaseURL: upstream.URL + "/published", Enabled: true}}
	cfg.Models = []modelrouter.Model{{ID: "model-a", DisplayName: "A", EndpointID: "shared", UpstreamModel: "fixture-model", Enabled: true}}
	if err := catalog.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.SetDraftEndpointSecret("shared", publishedKey); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	defer server.Close()
	global := pbconnect.NewModelRouterServiceClient(server.Client(), server.URL)
	state, err := global.GetState(ctx, connect.NewRequest(&v1.GetStateRequest{}))
	if err != nil || state.Msg.LoadError != "" {
		t.Fatalf("load: %v", err)
	}
	draft := state.Msg.Active
	draft.Endpoints[0].BaseUrl = upstream.URL + "/preview"
	save := connect.NewRequest(&v1.SaveDraftRequest{Configuration: draft})
	save.Header().Set("X-FrostAgent-Catalog-Draft", owner)
	if res, err := global.SaveDraft(ctx, save); err != nil || !res.Msg.Success {
		t.Fatalf("save: %v %v", res, err)
	}
	key := connect.NewRequest(&v1.SetDraftEndpointSecretRequest{EndpointId: "shared", ApiKey: previewKey})
	key.Header().Set("X-FrostAgent-Catalog-Draft", owner)
	if res, err := global.SetDraftEndpointSecret(ctx, key); err != nil || !res.Msg.Success {
		t.Fatalf("set key: %v", err)
	}
	// Both a valid draft and a published credential exist. Neither authorizes a
	// preview without an explicitly selected, live official plugin.
	assertUnavailable := func(t *testing.T, id string) {
		t.Helper()
		before := calls.Load()
		assertModelPreviewsUnavailable(t, server, id, owner, "shared", "model-a")
		if calls.Load() != before {
			t.Fatal("unauthorized preview reached upstream")
		}
	}
	assertUnavailable(t, "") // No instances yet; editing and staging a key succeeded.
	start := func(name string) Info {
		info := create(t, m, name)
		if err := m.Enable(info.ID, true); err != nil {
			t.Fatal(err)
		}
		assertUnavailable(t, "") // Even a single active instance is not an implicit selection.
		return info
	}
	selected := start("selected")
	other := start("other")
	bot := pbconnect.NewBotStatusServiceClient(server.Client(), server.URL+"/instances/"+selected.ID)
	list := func(id, page string, active bool) bool {
		req := connect.NewRequest(&v1.ListUpstreamModelsRequest{EndpointId: "shared", ActiveOnly: active})
		req.Header().Set("X-Instance-ID", id)
		req.Header().Set("X-FrostAgent-Catalog-Draft", page)
		res, err := global.ListUpstreamModels(ctx, req)
		return err == nil && res.Msg.Error == "" && strings.Join(res.Msg.Models, ",") == "fixture-model"
	}
	if list(selected.ID, "foreign", false) || list("invalid", owner, false) || calls.Load() != 0 {
		t.Fatal("unowned draft or invalid selection reached upstream")
	}
	if !list(selected.ID, "foreign", true) {
		t.Fatal("active-only discovery failed with a pending draft")
	}
	for _, test := range []struct {
		name string
		call func() bool
	}{
		{"list", func() bool { return list(selected.ID, owner, false) }},
		{"test", func() bool {
			req := connect.NewRequest(&v1.TestModelRequest{ModelId: "model-a"})
			req.Header().Set("X-Instance-ID", selected.ID)
			req.Header().Set("X-FrostAgent-Catalog-Draft", owner)
			res, err := global.TestModel(ctx, req)
			return err == nil && res.Msg.Success && res.Msg.Content == "fixture reply"
		}},
		{"balance", func() bool {
			res, err := bot.TestBalanceQueryConfig(ctx, connect.NewRequest(&v1.TestBalanceQueryConfigRequest{
				ProviderId: "shared", Curl: "curl " + upstream.URL + "/balance -H 'Authorization: Bearer {{API_KEY}}'",
			}))
			return err == nil && res.Msg.Ok && strings.Contains(res.Msg.Message, `"balance":42`)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			block.Store(true)
			done := make(chan bool, 1)
			go func() { done <- test.call() }()
			select {
			case <-arrived:
			case <-done:
				t.Fatal("request ended before reaching upstream")
			case <-time.After(3 * time.Second):
				t.Fatal("request did not reach upstream")
			}
			toggle := func(action string) {
				t.Helper()
				rec, _ := nativeStatusHTTP(t, m, selected.ID, token, http.MethodPost, `{"id":"model-router","action":"`+action+`"}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s blocked: %d", action, rec.Code)
				}
			}
			toggle("disable")
			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("provider retirement left upstream open")
			}
			select {
			case ok := <-done:
				if ok {
					t.Fatal("accepted a late response")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("retired call did not return")
			}
			block.Store(false)
			assertUnavailable(t, selected.ID)
			before := calls.Load()
			if test.call() || calls.Load() != before {
				t.Fatal("disabled provider fell back to another instance")
			}
			if !list(other.ID, owner, false) {
				t.Fatal("other provider unavailable")
			}
			toggle("enable")
			if !test.call() {
				t.Fatal("request did not recover")
			}
		})
	}
}
