//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

func TestControlledModelExtensionConsumerAcrossProviders(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-consumer")
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, info.ID, official.server.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	script := adapterLoadFixture(t, "extension-model-consumer")
	const consumerID = "fixture-model-consumer"
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt, Engine: rt.Engine, Hub: rt.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{Instance: info.ID, PluginID: consumerID, ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec: pluginpoc.ExtensionSpec{
			RequiresServices: []string{modelservice.Name},
			ProvidesServices: []pluginpoc.ExtensionServiceSpec{{Name: "modelprobe", Operations: []string{"chat", "stream", "embed"}}},
		},
		Script: script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, consumerID, pluginlife.Active)
	var probe atomic.Pointer[pluginlife.Run]
	err = graph.Register(t.Context(), pluginlife.Definition{
		ID: "test-model-probe", Version: "1.0.0", Source: pluginlife.Native, RequiresServices: []string{"modelprobe"},
		Activate: func(_ context.Context, run *pluginlife.Run) error { probe.Store(run); return nil },
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(operation string, expected ...string) {
		t.Helper()
		adapterWaitState(t, graph, "test-model-probe", pluginlife.Active)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		out, err := probe.Load().ServiceByName("modelprobe").CallOperation(ctx, operation, nil)
		if err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		body, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range expected {
			if !strings.Contains(string(body), value) {
				t.Fatalf("%s: missing %s in %s", operation, value, body)
			}
		}
		for _, private := range []string{modelFixtureOfficialKey, modelFixtureTSKey, "http://", "provider_state", "api_key"} {
			if strings.Contains(string(body), private) {
				t.Fatal("consumer received provider-private metadata")
			}
		}
	}
	invoke("chat", "official-reply", modelFixtureOfficialMD, `"TotalTokens":3`)
	old := probe.Load().ServiceByName("modelprobe")
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, consumerID, pluginlife.Waiting)
	ts := newTSModelMock(t)
	modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	invoke("chat", "ts-reply", modelFixtureTSModel, `"TotalTokens":5`)
	invoke("stream", `"parts":["stream-default"]`, `"Content":"stream-default"`)
	invoke("embed", `"Vectors":[[1,0],[0,1]]`, `"TotalTokens":4`)
	if out, err := old.CallOperation(t.Context(), "chat", nil); out != nil || !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old consumer escaped retirement: %v", err)
	}
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, consumerID, pluginlife.Waiting)
	if err := graph.Enable(t.Context(), modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	invoke("chat", "official-reply", modelFixtureOfficialMD)
	if official.calls.Load() != 2 || ts.calls.Load() != 3 {
		t.Fatalf("unexpected requests: official=%d TS=%d", official.calls.Load(), ts.calls.Load())
	}
}
