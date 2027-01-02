package instance

import (
	"context"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func kvOnlyStorageClient(t *testing.T, db *storage.DB, dir, instanceID, pluginID string) (pluginstorage.Client, func()) {
	t.Helper()
	quota, err := pluginquota.NewManager(db, dir, instanceID)
	if err != nil {
		t.Fatal(err)
	}
	manager := pluginlife.New(t.Context(), nil)
	storageDef, err := pluginstorage.DefinitionWithQuota(db, instanceID, "test", quota)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(t.Context(), storageDef, true); err != nil {
		t.Fatal(err)
	}
	ready := make(chan pluginstorage.Client, 1)
	def := pluginlife.Definition{
		ID: pluginID, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{pluginstorage.ServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			ready <- pluginstorage.ForRun(run)
			return nil
		},
	}
	if err := manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	select {
	case client := <-ready:
		return client, func() { _ = manager.Close() }
	case <-time.After(5 * time.Second):
		t.Fatal("KV-only consumer did not activate")
		return pluginstorage.Client{}, func() {}
	}
}
