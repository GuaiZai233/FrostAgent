package modelrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func registerModel(t *testing.T, db *storage.DB, usage *tokenusage.Store, scopes ...*runtimescope.Scope) (*pluginlife.Manager, *modelservice.Client) {
	t.Helper()
	graph := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
	})
	var client atomic.Pointer[modelservice.Client]
	consumer := pluginlife.Definition{ID: "reader", Source: pluginlife.Native, Version: "test",
		RequiresServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			client.Store(modelservice.ForRun(run))
			return nil
		},
	}
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	if status, _ := graph.Status(consumer.ID); status.State != pluginlife.Waiting {
		t.Fatal("model consumer started without a provider")
	}
	plugin := Plugin{DB: db, InstanceID: "instance-a", Usage: usage, Scope: runtimescope.First(scopes)}
	if err := graph.Register(t.Context(), plugin.Definition("test"), true); err != nil {
		t.Fatal(err)
	}
	if status, ok := graph.ServiceStatus(modelservice.Name); !ok || status.ProviderID != PluginID || client.Load() == nil {
		t.Fatal("official plugin did not wake the consumer")
	}
	return graph, client.Load()
}

func TestModelServiceSnapshotAndWorkloads(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			db := catalogTestDB(t, backend)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				key, model := "synthetic-old-key", "upstream-a"
				if strings.HasPrefix(r.URL.Path, "/new/") {
					key, model = "synthetic-new-key", "upstream-new"
				}
				if r.Header.Get("Authorization") != "Bearer "+key || req.Model != model {
					t.Error("mixed route, model or credential revisions")
				}
				if strings.HasSuffix(r.URL.Path, "/embeddings") {
					fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
			}))
			defer server.Close()
			catalog := seedCatalog(t, db, server.URL+"/old/v1")
			routes := NewSQL(db, "instance-a")
			cfg := routes.Draft()
			for _, workload := range Workloads {
				cfg.GlobalBindings[workload] = Binding{Mode: BindingModel, ModelID: "model-a"}
			}
			cfg.GroupOverrides = []GroupOverride{{Platform: "qq", GroupID: "fixture-group", Bindings: map[Workload]Binding{
				WorkloadDialogue: {Mode: BindingModel, ModelID: "model-b"},
				WorkloadVision:   {Mode: BindingFollowDialogue},
				WorkloadSubagent: {Mode: BindingDisabled},
			}}}
			if err := routes.SaveDraft(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := routes.Publish(); err != nil {
				t.Fatal(err)
			}
			usage, err := tokenusage.New(db, "instance-a", "")
			if err != nil {
				t.Fatal(err)
			}
			graph, client := registerModel(t, db, usage)
			ctx := t.Context()
			old := client.Snapshot(ctx)
			pinned := client.WithSnapshot(ctx, old)
			group := modelservice.Scope{Platform: " OneBot ", GroupID: "fixture-group"}
			vision, err := old.Resolve(ctx, modelservice.WorkloadVision, group)
			if err != nil || vision.Mode != modelservice.BindingFollowDialogue || vision.UpstreamModel != "upstream-b" || vision.DisplayNameOrUpstream() != "Model B" {
				t.Fatalf("group vision = %+v, %v", vision, err)
			}
			if _, err := old.Resolve(ctx, modelservice.WorkloadSubagent, group); !errors.Is(err, modelservice.ErrDisabled) {
				t.Fatalf("disabled: %v", err)
			}
			metadata, err := json.Marshal([]any{old, vision})
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"synthetic-old-key", server.URL, "shared", "APIKey", "APIFormat", "Endpoint"} {
				if strings.Contains(string(metadata), forbidden) {
					t.Fatal("private provider data in public metadata")
				}
			}
			reference, err := routes.Resolve(WorkloadEmbedding, Scope{})
			if err != nil {
				t.Fatal(err)
			}
			vector, embed, err := client.EmbeddingSession(pinned, modelservice.Scope{})
			if err != nil || vector.EmbeddingFingerprint != EmbeddingFingerprint(reference) {
				t.Fatalf("vector identity changed: %v", err)
			}
			cfg = catalog.Draft()
			cfg.Endpoints[0].BaseURL = server.URL + "/new/v1"
			cfg.Models[0].UpstreamModel = "upstream-new"
			if err := catalog.SaveDraft(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := catalog.SetDraftEndpointSecret("shared", "synthetic-new-key"); err != nil {
				t.Fatal(err)
			}
			if _, err := catalog.Publish(); err != nil {
				t.Fatal(err)
			}
			if client.Snapshot(ctx).CatalogRevision() == old.CatalogRevision() {
				t.Fatal("catalog publication not visible")
			}
			req := core.ChatRequest{Model: "caller-cannot-change-route", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "hello"}}}
			if _, err := client.Provider(modelservice.WorkloadDialogue, time.Second).Stream(pinned, req, func(context.Context, string) error {
				t.Error("synthesized a stream on a non-streaming route")
				return nil
			}); !errors.Is(err, modelservice.ErrNoStream) || calls.Load() != 0 {
				t.Fatalf("unsupported stream: %v, requests=%d", err, calls.Load())
			}
			for _, workload := range Workloads {
				if workload == WorkloadEmbedding {
					continue
				}
				// Default media usage belongs to vision; sticker summaries override it.
				call := req
				if workload == WorkloadVision {
					call.UsageModule = "sticker_summary"
				}
				resp, err := client.Provider(workload, time.Second).Chat(pinned, call)
				if err != nil || resp.Message.Content != "done" || resp.Usage.TotalTokens != 3 {
					t.Fatalf("workload %s: %v", workload, err)
				}
			}
			input := core.EmbeddingRequest{Model: "not-the-selected-model", Input: []string{"memory"}}
			vectors, err := embed.Embed(ctx, input)
			if err != nil || len(vectors.Vectors) != 1 || vectors.Vectors[0][0] != 1 || vectors.Usage.TotalTokens != 3 {
				t.Fatalf("embedding: %v", err)
			}
			req.UsageModule = "security"
			if _, err := client.Provider(modelservice.WorkloadDialogue, time.Second).Chat(ctx, req); err != nil {
				t.Fatal(err)
			}
			stats, err := usage.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var requests int64
			for _, row := range stats.Modules {
				if row.Requests != 1 || row.Total.Value != 3 {
					t.Errorf("bad attribution: %+v", row)
				}
				requests += row.Requests
			}
			if stats.Incomplete || requests != int64(len(Workloads)+1) {
				t.Fatalf("usage count %d, incomplete=%v", requests, stats.Incomplete)
			}
			media := client.Provider(modelservice.WorkloadMedia, time.Second)
			req.UsageModule = string(modelservice.WorkloadMedia)
			if _, err := media.Chat(ctx, req); err != nil {
				t.Fatal(err)
			}
			req.UsageModule = "unknown-module"
			if _, err := media.Chat(ctx, req); !errors.Is(err, pluginlife.ErrOperation) {
				t.Errorf("accepted unknown usage module: %v", err)
			}
			stats, err = usage.Snapshot(ctx)
			if err != nil || stats.Incomplete || int(calls.Load()) != len(Workloads)+2 {
				t.Fatalf("invalid module made a paid request or lost media usage: calls=%d incomplete=%v err=%v", calls.Load(), stats.Incomplete, err)
			}
			for _, row := range stats.Modules {
				if row.Module == "vision" && (row.Requests != 2 || row.Total.Value != 6) {
					t.Errorf("explicit media attribution: %+v", row)
				}
			}
			req.UsageModule = ""
			if err := graph.Remove(PluginID); err == nil {
				t.Fatal("uninstalled native plugin")
			}
			if err := graph.Disable(PluginID); err != nil {
				t.Fatal(err)
			}
			if err := graph.Enable(ctx, PluginID); err != nil {
				t.Fatal(err)
			}
			if _, err := embed.Embed(ctx, input); !errors.Is(err, pluginlife.ErrRetired) {
				t.Fatalf("stale embedding: %v", err)
			}
			if _, err := old.Resolve(ctx, modelservice.WorkloadDialogue, group); !errors.Is(err, pluginlife.ErrRetired) {
				t.Fatalf("stale metadata: %v", err)
			}
			if _, err := client.Provider(modelservice.WorkloadDialogue, time.Second).Chat(pinned, req); !errors.Is(err, pluginlife.ErrRetired) {
				t.Fatalf("stale chat: %v", err)
			}
			if int(calls.Load()) != len(Workloads)+2 {
				t.Fatal("retired service invoked HTTP")
			}
		})
	}
}
