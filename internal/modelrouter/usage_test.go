package modelrouter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func TestRoutedWorkloadsRecordUsageOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire map[string]any
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		if wire["UsageModule"] != nil || wire["usage_module"] != nil {
			t.Error("local module metadata leaked upstream")
		}
		if r.URL.Path == "/embeddings" {
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":6,"total_tokens":6}}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"synthetic"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}}`)
	}))
	defer server.Close()
	m := modelrouter.New(filepath.Join(t.TempDir(), "model_router.json"))
	cfg := m.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{ID: "endpoint_test", DisplayName: "Test endpoint", BaseURL: server.URL, APIKeySource: modelrouter.APIKeyStorageManual, Enabled: true}}
	cfg.Models = []modelrouter.Model{{ID: "model_test", DisplayName: "Test model", EndpointID: "endpoint_test", UpstreamModel: "model-1", Enabled: true}}
	for _, workload := range modelrouter.Workloads {
		cfg.GlobalBindings[workload] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "model_test"}
	}
	if err := m.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Publish(); err != nil {
		t.Fatal(err)
	}
	usage, _ := tokenusage.New(nil, "", "")
	m.SetUsageStore(usage)
	client := modeltest.Client(t, m)
	for _, workload := range modelrouter.Workloads {
		if workload == modelrouter.WorkloadEmbedding {
			continue
		}
		provider := client.Provider(workload, time.Second)
		if _, err := provider.Chat(context.Background(), core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "synthetic"}}}); err != nil {
			t.Fatal(err)
		}
	}
	// The sticker parser rejects this text, but its model request still consumed tokens.
	v := sticker.LLMVisionCaller{Provider: client.Provider(modelrouter.WorkloadVision, time.Second), ModelName: "synthetic"}
	if _, _, _, err := v.Describe("c3ludGhldGlj", "image/png"); err == nil {
		t.Fatal("invalid sticker response unexpectedly accepted")
	}
	if _, err := client.Provider(modelrouter.WorkloadDialogue, time.Second).Chat(context.Background(), core.ChatRequest{UsageModule: "security"}); err != nil {
		t.Fatal(err)
	}
	_, embedding, err := client.EmbeddingSession(context.Background(), modelrouter.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := embedding.Embed(context.Background(), core.EmbeddingRequest{Input: []string{"synthetic"}}); err != nil {
		t.Fatal(err)
	}
	snap, err := usage.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var requests int64
	for _, row := range snap.Modules {
		count, tokens := int64(1), int64(15)
		switch row.Module {
		case "vision":
			// One vision and one media request share this bucket.
			count, tokens = 2, 30
		case "embedding":
			tokens = 6
		}
		if row.Requests != count || row.Total.Value != tokens {
			t.Errorf("incorrect attribution: %+v", row)
		}
		requests += row.Requests
	}
	if snap.Incomplete || requests != int64(len(modelrouter.Workloads)+2) {
		t.Fatalf("usage count %d, incomplete=%v", requests, snap.Incomplete)
	}
}
