// Package modeltest runs consumer fixtures through a real model service graph.
package modeltest

import (
	"context"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// Client allows tests to prepare and publish a catalog through manager without
// handing the consumer a direct execution path to it.
func Client(t testing.TB, manager *modelrouter.Manager) *modelservice.Client {
	t.Helper()
	client, _ := Bind(t, manager)
	return client
}

func Definition(manager *modelrouter.Manager, admin *modelrouter.Administration) pluginlife.Definition {
	return pluginlife.Definition{
		ID: modelrouter.PluginID, Version: "test", Source: pluginlife.Native,
		ProvidesServices: []string{modelservice.Name, balancequery.ReferenceService},
		Activate:         func(_ context.Context, run *pluginlife.Run) error { return manager.Provide(run, admin) },
	}
}

func Bind(t testing.TB, manager *modelrouter.Manager) (*modelservice.Client, *modelrouter.Administration) {
	t.Helper()
	graph := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
	})
	admin := &modelrouter.Administration{}
	provider := Definition(manager, admin)
	var client modelservice.Client
	for _, def := range []pluginlife.Definition{provider, modelservice.LegacyConsumer("test", &client)} {
		if err := graph.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	return &client, admin
}
