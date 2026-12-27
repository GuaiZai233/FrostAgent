package instance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

func TestNativeCatalogFollowsDefinitions(t *testing.T) {
	m := testManager(t)
	const token = "catalog-test-token"
	if err := m.GlobalConfig().Update("CONTROL_TOKEN", token, false); err != nil {
		t.Fatal(err)
	}
	m.additionalPlugins = func() []pluginlife.Definition {
		activate := func(context.Context, *pluginlife.Run) error { return nil }
		return []pluginlife.Definition{
			{ID: "fixture-native", Version: "2", Source: pluginlife.Native, Activate: activate},
			{ID: "fixture-local", Version: "1", Source: pluginlife.Local, Activate: activate},
		}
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
	const token = "catalog-offline-token"
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
	var activated int
	m.additionalPlugins = func() []pluginlife.Definition {
		return []pluginlife.Definition{{ID: "fixture-owner", Source: pluginlife.Native, Version: "1", RequiresServices: []string{"storage"}, Activate: func(ctx context.Context, r *pluginlife.Run) error {
			activated++
			return pluginstorage.ForRun(r).KVSet(ctx, "fixture", "preserved")
		}}}
	}
	id := create(t, m, "offline-catalog").ID
	i := m.instances[id]
	want := slices.Clone(i.runtime.assembly.nativeIDs)
	injected := errors.New("offline candidate fault")
	var failedCandidates int
	m.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		return buildRuntime(candidateHost(m, item, config, enabled), func(b *runtimeBuild) error {
			if err := configureLegacy(b); err != nil {
				return err
			}
			failedCandidates++
			return injected
		})
	}
	if err := m.Restart(id); !errors.Is(err, injected) || failedCandidates != 2 || i.runtime != nil {
		t.Fatalf("restart did not leave an offline instance: runtime=%p failed candidates=%d err=%v", i.runtime, failedCandidates, err)
	}
	overview, err := m.PluginDataOverview(t.Context(), id)
	if err != nil || len(want) == 0 || !slices.Equal(overview.NativeIDs, want) {
		t.Fatalf("offline definitions: %v, want %v, err %v", overview.NativeIDs, want, err)
	}
	for _, invalid := range []string{"missing", artifacts.Local} {
		if response, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"`+invalid+`","action":"disable"}`); response.Code != http.StatusBadRequest {
			t.Fatalf("unknown offline plugin %q: %d", invalid, response.Code)
		}
	}
	if response, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"fixture-owner","action":"disable"}`); response.Code != http.StatusConflict {
		t.Fatalf("offline builtin: %d", response.Code)
	}
	for _, pluginID := range want {
		if err := m.PurgePluginData(id, pluginID); !errors.Is(err, pluginbackup.ErrInvalid) {
			t.Fatalf("offline purge of %s: %v", pluginID, err)
		}
	}
	after, err := m.PluginDataOverview(t.Context(), id)
	if err != nil || activated != 1 || !slices.ContainsFunc(after.Owners, func(owner PluginOwnerSummary) bool {
		return owner.PluginID == "fixture-owner" && owner.Native && owner.Usage.TotalBytes > 0
	}) {
		t.Fatalf("offline owner lost or activated: %+v count=%d err=%v", after, activated, err)
	}
}

func TestNativeCatalogRejectsUnmanageableIDs(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "catalog-validation").ID
	i := m.instances[id]
	for _, invalid := range []string{artifacts.Local, artifacts.Bundled, artifacts.Sticker, "team:alerts", strings.Repeat("x", 257), "cache"} {
		host := candidateHost(m, i, i.config, true)
		host.additionalPlugins = func() []pluginlife.Definition {
			return []pluginlife.Definition{{ID: invalid, Source: pluginlife.Native, Version: "1", Activate: func(context.Context, *pluginlife.Run) error {
				t.Fatal("invalid definition activated")
				return nil
			}}}
		}
		if rt, err := buildRuntime(host, configureLegacy); rt != nil || err == nil || !strings.Contains(err.Error(), "native plugin ID") {
			t.Fatalf("invalid owner %q built: %p %v", invalid, rt, err)
		}
	}
}

func TestNativeManagementRejectsTrailingJSON(t *testing.T) {
	const token = "fixture-strict-token"
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
	id := create(t, m, "catalog-json").ID
	for _, extra := range []string{"]", "}", "{}"} {
		if rec, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"cache","action":"disable"}`+extra); rec.Code != http.StatusBadRequest {
			t.Fatalf("trailing %q accepted: %d", extra, rec.Code)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/instances/"+id+"/plugins/purge", strings.NewReader(`{"id":"fixture","confirm":true}`+extra))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid purge %q returned %d: %s", extra, rec.Code, rec.Body)
		}
	}
	if status, _ := m.instances[id].runtime.assembly.lifecycle.Status("cache"); !status.Enabled {
		t.Fatal("invalid request changed intent")
	}
}
