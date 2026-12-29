package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestModelReleaseRejectsUnsupportedIntent(t *testing.T) {
	m := testManager(t)
	for _, tc := range []struct {
		id      string
		version int
	}{{"future-provider", 1}, {"model-router", 2}, {"model-consumers", 2}} {
		info := create(t, m, tc.id)
		data := []byte(`{"enabled":false}`)
		releaseCheck(t, m.db.SaveModulePayload(t.Context(), info.ID, storage.ModulePayload{
			ModuleID: nativeIntentModuleID, RecordID: tc.id, FormatVersion: tc.version,
			Data: data, SHA256: storage.ModulePayloadDigest(data),
		}, nil))
		if _, err := loadNativePluginIntents(t.Context(), m.db, info.ID, []string{"model-router", "model-consumers"}); err == nil {
			t.Fatalf("accepted unsupported %s format %d", tc.id, tc.version)
		}
	}
}

// A missing key means no explicit record, not an explicit enable.
func modelReleaseCases() map[string]map[string]bool {
	return map[string]map[string]bool{
		"unchanged":    {},
		"router-off":   {"model-router": false},
		"router-on":    {"model-router": true},
		"consumer-off": {"model-consumers": false},
		"consumer-on":  {"model-consumers": true},
		"both-off":     {"model-router": false, "model-consumers": false},
	}
}

type modelReleaseFixture struct {
	Root string
	DB   storage.Config
}

func releaseCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f modelReleaseFixture) open(t *testing.T, seed bool) *Manager {
	t.Helper()
	db, err := storage.OpenWithConfig(t.Context(), f.Root, f.DB)
	releaseCheck(t, err)
	t.Cleanup(func() { _ = db.Close() })
	if db.Backend != f.DB.Backend {
		t.Fatalf("wrong backend: %s", db.Backend)
	}
	if seed {
		global, err := instanceconfig.OpenDatabase(db, "", true)
		releaseCheck(t, err)
		releaseCheck(t, global.Update("SANDBOX_ENABLED", "false", false))
	}
	m, err := NewDatabaseWithDB(f.Root, db)
	releaseCheck(t, err)
	t.Cleanup(m.Close)
	return m
}

func releaseHistory(t *testing.T, m *Manager, info Info, phase string) {
	t.Helper()
	store := chathistory.NewStore(m.db, info.ID)
	rows, err := store.Export(t.Context())
	releaseCheck(t, err)
	stages := []string{"seed", "upgrade", "rollback", "verify"}
	if len(rows) != slices.Index(stages, phase) {
		t.Fatalf("%s: unexpected history length %d at %s", info.Name, len(rows), phase)
	}
	for i, stage := range stages[:3] {
		record := chathistory.Record{
			Scope: chathistory.Scope{Platform: "fixture", MessageType: "private", TargetID: "fixture-peer"},
			ID:    info.ID + "-" + stage, Content: info.Name + ":" + stage, Role: "user",
			OccurredAt: time.Unix(int64(i+1), 0).UTC(), DeliveryStatus: "received",
		}
		if i == len(rows) {
			releaseCheck(t, store.Save(t.Context(), record))
			return
		}
		if rows[i] != record {
			t.Fatalf("%s: history changed at %s", info.Name, stage)
		}
	}
}

func checkModelRelease(t *testing.T, m *Manager, info Info, explicit map[string]bool) {
	t.Helper()
	if !info.Enabled || info.Error != "" {
		t.Fatalf("%s: instance did not start: %s", info.Name, info.Error)
	}
	graph := nativeInstanceGraph(t, m, info.ID)
	router, consumer := true, true
	for id, enabled := range explicit {
		switch id {
		case "model-router":
			router = enabled
		case "model-consumers":
			consumer = enabled
		}
	}
	for id, enabled := range map[string]bool{"cache": false, "model-router": router, "model-consumers": consumer} {
		state := pluginlife.Active
		if !enabled {
			state = pluginlife.Disabled
		} else if id == "model-consumers" && !router {
			state = pluginlife.Waiting
		}
		if s, ok := graph.Status(id); !ok || s.State != state || s.Enabled != enabled {
			t.Fatalf("%s: %s status %+v, want %s", info.Name, id, s, state)
		}
		row, found, err := m.db.ModulePayloadByID(t.Context(), info.ID, nativeIntentModuleID, id)
		releaseCheck(t, err)
		_, written := explicit[id]
		data := fmt.Sprintf(`{"enabled":%t}`, enabled)
		if found != (written || id == "cache") || found && (row.FormatVersion != 1 || row.RequiresRebind ||
			string(row.Data) != data || row.SHA256 != storage.ModulePayloadDigest([]byte(data))) {
			t.Fatalf("%s: %s intent changed", info.Name, id)
		}
	}
	if s, ok := graph.ServiceStatus("model"); ok != router || ok && s.ProviderID != "model-router" {
		t.Fatalf("%s: unexpected model provider %+v", info.Name, s)
	}
}

func checkReleaseCall(t *testing.T, m *Manager, info Info) {
	t.Helper()
	graph := nativeInstanceGraph(t, m, info.ID)
	if _, ok := graph.ServiceStatus("model"); !ok {
		server := httptest.NewServer(m)
		defer server.Close()
		assertModelPreviewsUnavailable(t, server, info.ID, "fixture-owner", "fixture-official-endpoint", "official-model-entry")
	}
	req := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "release-check"}}}
	reply, err := m.instances[info.ID].runtime.Engine.Models.Dialogue(5*time.Second).Chat(t.Context(), req)
	if s, _ := graph.Status("model-consumers"); s.State == pluginlife.Active {
		if err != nil || reply == nil || reply.Message.Content != "official-reply" {
			t.Fatalf("%s: official call failed: %v", info.Name, err)
		}
	} else if reply != nil || !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("%s: inactive consumer did not fail closed: %v", info.Name, err)
	}
}

// TestModelReleaseProbe runs only in the separate rollback binary. The driver
// supplies its disposable database over stdin, never via a deployment setting.
func TestModelReleaseProbe(t *testing.T) {
	phase := os.Getenv("FROSTAGENT_MODEL_PROBE")
	if phase == "" {
		t.Skip("requires the cross-release driver")
	}
	var fixture modelReleaseFixture
	releaseCheck(t, json.NewDecoder(os.Stdin).Decode(&fixture))
	if fixture.Root == "" || (phase != "seed" && phase != "rollback") {
		t.Fatal("invalid release fixture")
	}
	m := fixture.open(t, phase == "seed")
	cases := modelReleaseCases()
	if phase == "seed" {
		for name := range cases {
			info := create(t, m, name)
			releaseCheck(t, m.Enable(info.ID, true))
			releaseCheck(t, nativeInstanceGraph(t, m, info.ID).Disable("cache"))
			releaseHistory(t, m, info, "seed")
		}
	}
	infos, _ := m.List()
	if len(infos) != len(cases) {
		t.Fatalf("expected %d instances, got %d", len(cases), len(infos))
	}
	for _, info := range infos {
		want, ok := cases[info.Name]
		if !ok {
			t.Fatalf("unexpected instance %s", info.Name)
		}
		if phase == "seed" {
			checkModelRelease(t, m, info, nil)
			continue
		}
		checkModelRelease(t, m, info, want)
		checkReleaseCall(t, m, info)
		releaseHistory(t, m, info, "rollback")
		if info.Name == "both-off" {
			releaseCheck(t, nativeInstanceGraph(t, m, info.ID).Enable(t.Context(), "model-router"))
			want["model-router"] = true
		}
		checkModelRelease(t, m, info, want)
	}
	t.Logf("model probe completed: %s %s", fixture.DB.Backend, phase)
}
