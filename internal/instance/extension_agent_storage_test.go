//go:build plugins

package instance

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

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestPluginScheduledTypeScriptStorage(t *testing.T) {
	agentStorageRoundTrip(t, storage.Config{Backend: storage.SQLite})
}

func TestPostgresScheduledTypeScriptStorage(t *testing.T) {
	agentStorageRoundTrip(t, postgresRestoreConfig(t))
}

func agentStorageRoundTrip(t *testing.T, dbConfig storage.Config) {
	t.Helper()
	ctx, root := t.Context(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Inject the same engine-free builder before any persisted instance starts.
	open := func() *Manager {
		t.Helper()
		db, err := storage.OpenWithConfig(ctx, root, dbConfig)
		must(err)
		if db.Backend != dbConfig.Backend {
			t.Fatalf("unexpected backend %s", db.Backend)
		}
		global, err := instanceconfig.OpenDatabase(db, "", true)
		must(err)
		m, err := newManager(root, global, db, managedRuntimeBuilder(func(b *runtimeBuild) error {
			initRuntimeModels(b)
			return nil
		}))
		must(err)
		t.Cleanup(m.Close)
		return m
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Messages []struct{ Role, Content string }
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Messages) != 2 || request.Messages[0].Role != "system" || !strings.HasPrefix(request.Messages[0].Content, "Community forecast.") {
			http.Error(w, "invalid forecast prompt", http.StatusBadRequest)
			return
		}
		units := "default"
		switch prompt := request.Messages[0].Content; {
		case strings.HasSuffix(prompt, "Use Celsius."):
			units = "metric"
		case strings.HasSuffix(prompt, "Use Fahrenheit."):
			units = "imperial"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"total_tokens":7}}`, units)
	}))
	t.Cleanup(server.Close)

	m := open()
	const key, owner = "forecast.units", "community-agent"
	seed := func(id, plugin, value string) {
		t.Helper()
		client, closeClient := kvOnlyStorageClient(t, m.db, m.dir(id), id, plugin)
		defer closeClient()
		must(client.KVSet(ctx, key, value))
	}
	checkData := func(id, plugin, want string) {
		t.Helper()
		data, err := pluginstorage.ExportOwner(ctx, m.db, id, plugin)
		must(err)
		if len(data.Tables) != 0 || len(data.KV) != 1 || data.KV[0].Key != key || string(data.KV[0].Value) != fmt.Sprintf("%q", want) {
			t.Fatalf("unexpected data for %s/%s", id, plugin)
		}
	}
	register := func(rt *Runtime) (*agentservice.Client, AgentExtensionAdapterConfig) {
		t.Helper()
		graph := rt.assembly.lifecycle
		if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil {
			t.Fatal("unexpected official agent")
		}
		if _, ok := graph.Status(owner); ok {
			t.Fatal("controlled agent registered without a fresh grant")
		}
		client := new(agentservice.Client)
		must(graph.Register(ctx, agentservice.LegacyConsumer("test", client), true))
		cfg := agentFixture(t, rt, func(context.Context, pluginpoc.CapabilityRequest) (string, error) {
			t.Error("unexpected query")
			return "false", nil
		})
		denied := cfg
		denied.Identity.PluginID = llm.AgentPluginID
		if err := m.RegisterControlledAgent(ctx, denied); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("reserved storage owner admitted: %v", err)
		}
		denied = cfg
		denied.GrantedCapabilities = nil
		if err := m.RegisterControlledAgent(ctx, denied); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("missing grant accepted: %v", err)
		}
		must(m.RegisterControlledAgent(ctx, cfg))
		return client, cfg
	}
	preview := func(client *agentservice.Client, want string) {
		t.Helper()
		before := calls.Load()
		out, err := client.RunScheduledAgent(ctx, agentservice.ScheduledInput{TaskID: "forecast", Instruction: "private forecast task", Preview: true})
		if want == "" {
			if !errors.Is(err, pluginlife.ErrRetired) || out != (agentservice.ScheduledResult{}) || calls.Load() != before {
				t.Fatalf("inactive agent: %+v %v", out, err)
			}
			return
		}
		if err != nil || out.Output != want || out.Usage != 7 || calls.Load() != before+1 {
			t.Fatalf("expected %s, got %+v %v", want, out, err)
		}
	}

	id := create(t, m, "source").ID
	peer := create(t, m, "peer").ID
	for _, instance := range []string{id, peer} {
		seedInstanceOfficialCatalog(t, m, instance, server.URL)
		seed(instance, llm.AgentPluginID, "imperial")
	}
	seed(id, owner, "metric")
	rt := enabledRuntime(t, m, id)
	client, old := register(rt)
	graph := rt.assembly.lifecycle
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview(client, "metric")
	// The other instance has neither a community preference nor a fallback
	// to the official owner's preference under the very same key.
	other := enabledRuntime(t, m, peer)
	peerClient, _ := register(other)
	adapterWaitState(t, other.assembly.lifecycle, agentservice.ConsumerID, pluginlife.Active)
	preview(peerClient, "default")
	must(graph.Disable(owner))
	preview(client, "")
	checkData(id, owner, "metric")
	must(graph.Enable(ctx, owner))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview(client, "metric")
	must(graph.Disable(pluginstorage.PluginID))
	adapterWaitState(t, graph, owner, pluginlife.Waiting)
	preview(client, "")
	preview(peerClient, "default")
	archive, err := m.InstanceZIP(id)
	must(err)
	m.Close()
	m = open()
	preview(client, "")
	if err := m.RegisterControlledAgent(ctx, old); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("previous runtime accepted: %v", err)
	}
	restored, err := m.RestoreInstanceZIP("copy", archive)
	must(err)
	if restored.Enabled {
		t.Fatal("backup started the instance")
	}
	for _, instance := range []string{id, restored.ID} {
		rt := m.instances[instance].runtime
		if instance == restored.ID {
			rt = enabledRuntime(t, m, instance)
		}
		graph := rt.assembly.lifecycle
		adapterWaitState(t, graph, pluginstorage.PluginID, pluginlife.Disabled)
		current, _ := register(rt)
		adapterWaitState(t, graph, owner, pluginlife.Waiting)
		preview(current, "")
		must(graph.Enable(ctx, pluginstorage.PluginID))
		adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
		preview(current, "metric")
		checkData(instance, owner, "metric")
		checkData(instance, llm.AgentPluginID, "imperial")
	}
}
