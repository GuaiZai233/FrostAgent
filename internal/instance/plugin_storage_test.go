package instance

import (
	"errors"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestBuiltinStoragePluginRuntimeLifecycle(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "storage-runtime").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt == nil || rt.assembly == nil || rt.assembly.lifecycle == nil {
		t.Fatal("runtime lifecycle missing")
	}
	graph := rt.assembly.lifecycle
	status, ok := graph.ServiceStatus("storage")
	if !ok || status.ProviderID != "storage" || status.Held {
		t.Fatalf("builtin storage service status: %+v %t", status, ok)
	}
	active, ok := graph.Status("storage")
	if !ok || active.Source != pluginlife.Native || active.State != pluginlife.Active {
		t.Fatalf("builtin storage plugin status: %+v %t", active, ok)
	}
	if err := graph.Remove("storage"); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatalf("native storage plugin remove: %v", err)
	}
	if err := graph.Disable("storage"); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.ServiceStatus("storage"); ok {
		t.Fatal("disabled storage service still visible")
	}
	if err := graph.Enable(t.Context(), "storage"); err != nil {
		t.Fatal(err)
	}
	status, ok = graph.ServiceStatus("storage")
	if !ok || status.ProviderID != "storage" || status.Generation == active.Generation {
		t.Fatalf("re-enabled storage service status: %+v %t", status, ok)
	}
}
