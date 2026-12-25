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

func TestBuiltinResourcePluginsRuntimeLifecycle(t *testing.T) {
	ctx := t.Context()
	m := testManager(t)
	id := create(t, m, "resource-runtime").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt == nil || rt.assembly == nil || rt.assembly.lifecycle == nil {
		t.Fatal("runtime lifecycle missing")
	}
	quota := rt.PluginQuota()
	if quota == nil {
		t.Fatal("trusted plugin quota seam missing")
	}
	if err := quota.SetInstanceLimit(ctx, 4096); err != nil {
		t.Fatal(err)
	}
	limits, err := quota.Limits(ctx)
	if err != nil || limits.InstanceBytes != 4096 {
		t.Fatalf("trusted quota config = %+v %v", limits, err)
	}
	graph := rt.assembly.lifecycle
	for _, service := range []string{"files", "assets", "cache"} {
		status, ok := graph.ServiceStatus(service)
		if !ok || status.ProviderID != service || status.Held {
			t.Fatalf("builtin %s service status: %+v %t", service, status, ok)
		}
		active, ok := graph.Status(service)
		if !ok || active.Source != pluginlife.Native || active.State != pluginlife.Active {
			t.Fatalf("builtin %s plugin status: %+v %t", service, active, ok)
		}
		if err := graph.Remove(service); !errors.Is(err, pluginlife.ErrConflict) {
			t.Fatalf("native %s plugin remove: %v", service, err)
		}
		if err := graph.Disable(service); err != nil {
			t.Fatalf("disable %s: %v", service, err)
		}
		if _, ok := graph.ServiceStatus(service); ok {
			t.Fatalf("disabled %s service still visible", service)
		}
		if err := graph.Enable(ctx, service); err != nil {
			t.Fatalf("enable %s: %v", service, err)
		}
		again, ok := graph.ServiceStatus(service)
		if !ok || again.ProviderID != service || again.Generation == status.Generation {
			t.Fatalf("re-enabled %s service status: %+v %t", service, again, ok)
		}
	}
}
