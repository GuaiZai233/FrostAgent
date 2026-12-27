package instance

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestNativeCatalogFollowsDefinitions(t *testing.T) {
	m := testManager(t)
	const token = "catalog-test-token"
	if err := m.GlobalConfig().Update("CONTROL_TOKEN", token, false); err != nil {
		t.Fatal(err)
	}
	m.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		modules := append(builtinRuntimeModules(), RuntimeModule{Name: "fixtures", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
			activate := func(context.Context, *pluginlife.Run) error { return nil }
			return RuntimeContribution{plugins: []pluginlife.Definition{
				{ID: "fixture-native", Version: "2", Source: pluginlife.Native, Activate: activate},
				{ID: "fixture-local", Version: "1", Source: pluginlife.Local, Activate: activate},
			}}, nil
		}})
		return buildRuntimeWithModules(candidateHost(m, item, config, enabled), modules)
	}
	id := create(t, m, "native-catalog").ID
	response, statuses := nativeStatusHTTP(t, m, id, token, http.MethodGet, "")
	if response.Code != http.StatusOK || !nativeEntry(t, statuses, "fixture-native").Active {
		t.Fatalf("new definition not activated: %s", response.Body)
	}
	var ids []string
	for _, status := range statuses {
		ids = append(ids, status.ID)
	}
	if slices.Contains(ids, "fixture-local") {
		t.Fatal("local plugin exposed as a builtin")
	}
	if response, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"fixture-local","action":"disable"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("native management accepted local plugin: %d", response.Code)
	}
	if response, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"fixture-native","action":"disable"}`); response.Code != http.StatusOK {
		t.Fatal(response.Body)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	_, statuses = nativeStatusHTTP(t, m, id, token, http.MethodGet, "")
	if got := nativeEntry(t, statuses, "fixture-native"); got.Enabled || got.Active || got.Version != "2" || !got.Installed {
		t.Fatalf("new plugin intent after restart: %+v", got)
	}
	if err := m.SetPluginQuota(t.Context(), id, "fixture-native", 32); err != nil {
		t.Fatal(err)
	}
	overview, err := m.PluginDataOverview(t.Context(), id)
	if err != nil || !slices.Equal(overview.NativeIDs, ids) || !slices.ContainsFunc(overview.Owners, func(owner PluginOwnerSummary) bool {
		return owner.PluginID == "fixture-native" && owner.Native
	}) {
		t.Fatalf("inconsistent data overview: %+v %v", overview, err)
	}
	clear(overview.NativeIDs)
	if err := m.PurgePluginData(id, "fixture-native"); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("disabled builtin lost purge protection: %v", err)
	}
}

func TestNativeCatalogProtectsDataWithoutRuntime(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "offline-catalog").ID
	i := m.instances[id]
	want := i.runtime.assembly.nativeIDs
	if err := m.stop(id, i); err != nil {
		t.Fatal(err)
	}
	// A failed rebuild can leave the managed entry without a runtime.
	i.mu.Lock()
	i.runtime = nil
	i.mu.Unlock()
	overview, err := m.PluginDataOverview(t.Context(), id)
	if err != nil || len(want) == 0 || !slices.Equal(overview.NativeIDs, want) {
		t.Fatalf("offline definitions: %v, want %v, err %v", overview.NativeIDs, want, err)
	}
	for _, pluginID := range want {
		if err := m.PurgePluginData(id, pluginID); !errors.Is(err, pluginbackup.ErrInvalid) {
			t.Fatalf("offline purge of %s: %v", pluginID, err)
		}
	}
}
