package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestModelManagementReleasesOperationLockForPluginDisable(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(t *testing.T, client frostagentv1connect.ModelRouterServiceClient, ctx context.Context) (string, error)
	}{
		{
			name: "list upstream models",
			call: func(t *testing.T, client frostagentv1connect.ModelRouterServiceClient, ctx context.Context) (string, error) {
				response, err := client.ListUpstreamModels(ctx, connect.NewRequest(&v1.ListUpstreamModelsRequest{EndpointId: "shared", ActiveOnly: true}))
				if err != nil {
					return "", err
				}
				if response.Msg.GetError() != "" {
					return "", errors.New(response.Msg.GetError())
				}
				return strings.Join(response.Msg.GetModels(), ","), nil
			},
		},
		{
			name: "test model",
			call: func(t *testing.T, client frostagentv1connect.ModelRouterServiceClient, ctx context.Context) (string, error) {
				response, err := client.TestModel(ctx, connect.NewRequest(&v1.TestModelRequest{ModelId: "model-a", EndpointId: "shared", ActiveOnly: true}))
				if err != nil {
					return "", err
				}
				if response.Msg.GetError() != "" {
					return "", fmt.Errorf("%s", response.Msg.GetError())
				}
				return response.Msg.GetContent(), nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const token = "synthetic-control-token"
			var blocking atomic.Bool
			blocking.Store(true)
			arrived := make(chan struct{}, 1)
			release := make(chan struct{})
			finished := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if blocking.Load() {
					arrived <- struct{}{}
					<-release
					// The client canceled, but this handler ignores cancellation
					// and returns a late valid response that must be rejected.
					switch {
					case strings.HasSuffix(r.URL.Path, "/models"):
						fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
					case strings.HasSuffix(r.URL.Path, "/chat/completions"):
						fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture reply"}}]}`)
					}
					finished <- struct{}{}
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/models"):
					fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
				case strings.HasSuffix(r.URL.Path, "/chat/completions"):
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture reply"}}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()

			m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
			info := create(t, m, "model-management-gate")
			if err := m.Enable(info.ID, true); err != nil {
				t.Fatal(err)
			}
			graph := nativeInstanceGraph(t, m, info.ID)
			catalog := modelrouter.NewSQL(m.db, "")
			cfg := catalog.Draft()
			cfg.Endpoints = []modelrouter.Endpoint{{ID: "shared", DisplayName: "Shared", BaseURL: upstream.URL, Enabled: true}}
			cfg.Models = []modelrouter.Model{{ID: "model-a", DisplayName: "Model A", EndpointID: "shared", UpstreamModel: "fixture-model", Enabled: true}}
			if err := catalog.SaveDraft(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := catalog.SetDraftEndpointSecret("shared", "synthetic-provider-key"); err != nil {
				t.Fatal(err)
			}
			if _, err := catalog.Publish(); err != nil {
				t.Fatal(err)
			}
			routes := modelrouter.NewSQL(m.db, info.ID)
			binding := routes.Draft()
			binding.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "model-a"}
			if err := routes.SaveDraft(binding); err != nil {
				t.Fatal(err)
			}
			if _, err := routes.Publish(); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"model-router", "model-consumers"} {
				if status, ok := graph.Status(id); !ok || status.State != pluginlife.Active {
					t.Fatalf("initial plugin %s: %+v %t", id, status, ok)
				}
			}

			server := httptest.NewServer(m)
			defer server.Close()
			client := frostagentv1connect.NewModelRouterServiceClient(server.Client(), server.URL+"/instances/"+info.ID)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			type result struct {
				value string
				err   error
			}
			done := make(chan result, 1)
			go func() {
				value, err := tc.call(t, client, ctx)
				done <- result{value, err}
			}()
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream request did not start")
			}

			rec, statuses := nativeStatusHTTP(t, m, info.ID, token, http.MethodPost, `{"id":"model-router","action":"disable"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("disable blocked by management request: %d %s", rec.Code, rec.Body.String())
			}
			if status := nativeEntry(t, statuses, "model-router"); status.Enabled || status.State != string(pluginlife.Disabled) {
				t.Fatalf("model-router disable: %+v", status)
			}
			if status, ok := graph.Status("model-consumers"); !ok || status.State != pluginlife.Waiting {
				t.Fatalf("model consumer after disable: %+v %t", status, ok)
			}
			if _, ok := graph.ServiceStatus("model"); ok {
				t.Fatal("disabled model service remained registered")
			}
			close(release)
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("late upstream response did not finish")
			}
			select {
			case result := <-done:
				if result.err == nil {
					t.Fatalf("retired management request accepted late response %q", result.value)
				}
				for _, secret := range []string{"synthetic-provider-key", "synthetic-control-token"} {
					if strings.Contains(result.err.Error(), secret) {
						t.Fatal("management failure exposed a credential")
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("retired management request did not return")
			}

			state, err := client.GetState(ctx, connect.NewRequest(&v1.GetStateRequest{}))
			if err != nil || state.Msg.GetActive().GetEndpoints()[0].GetId() != "shared" || state.Msg.GetLoadError() != "" {
				t.Fatalf("configuration became unavailable while disabled: %v %v", state, err)
			}

			rec, statuses = nativeStatusHTTP(t, m, info.ID, token, http.MethodPost, `{"id":"model-router","action":"enable"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("enable model-router: %d %s", rec.Code, rec.Body.String())
			}
			if status := nativeEntry(t, statuses, "model-router"); !status.Enabled || status.State != string(pluginlife.Active) {
				t.Fatalf("model-router enable: %+v", status)
			}
			for _, id := range []string{"model-consumers"} {
				if status, ok := graph.Status(id); !ok || status.State != pluginlife.Active {
					t.Fatalf("plugin %s after enable: %+v %t", id, status, ok)
				}
			}
			blocking.Store(false)
			value, err := tc.call(t, client, ctx)
			if err != nil {
				t.Fatalf("restored management call: %v", err)
			}
			switch tc.name {
			case "list upstream models":
				if value != "model-a" {
					t.Fatalf("restored models = %q", value)
				}
			case "test model":
				if value != "fixture reply" {
					t.Fatalf("restored test result = %q", value)
				}
			}
		})
	}
}
