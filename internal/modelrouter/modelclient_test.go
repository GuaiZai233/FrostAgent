package modelrouter

import (
	"context"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// modelClient publishes this fixture through a real consumer generation.
func modelClient(t *testing.T, manager *Manager) *modelservice.Client {
	t.Helper()
	graph := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
	})
	var client modelservice.Client
	provider := pluginlife.Definition{
		ID: "official-fixture", Version: "test", Source: pluginlife.Native,
		ProvidesServices: []string{modelservice.Name, balancequery.ReferenceService},
		Activate:         func(_ context.Context, run *pluginlife.Run) error { return manager.Provide(run, nil) },
	}
	for _, def := range []pluginlife.Definition{provider, modelservice.LegacyConsumer("test", &client)} {
		if err := graph.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	return &client
}
