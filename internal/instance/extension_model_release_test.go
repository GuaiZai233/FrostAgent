//go:build plugins

package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestModelReleaseRoundTrip(t *testing.T) {
	modelReleaseRoundTrip(t, storage.Config{Backend: storage.SQLite})
}

func TestPostgresModelReleaseRoundTrip(t *testing.T) {
	modelReleaseRoundTrip(t, postgresRestoreConfig(t))
}

func modelReleaseRoundTrip(t *testing.T, cfg storage.Config) {
	t.Helper()
	binary := os.Getenv("FROSTAGENT_MODEL_COMPAT_BIN")
	if binary == "" {
		t.Skip("set FROSTAGENT_MODEL_COMPAT_BIN to the pinned compatibility test binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("expected an absolute path to the compatibility binary")
	}
	fixture := modelReleaseFixture{Root: t.TempDir(), DB: cfg}
	payload, err := json.Marshal(fixture)
	releaseCheck(t, err)
	compat := func(phase string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-test.run=^TestModelReleaseProbe$", "-test.v", "-test.timeout=100s")
		cmd.Env = append(os.Environ(), "FROSTAGENT_MODEL_PROBE="+phase)
		cmd.Stdin = bytes.NewReader(payload)
		out, err := cmd.CombinedOutput()
		marker := fmt.Sprintf("model probe completed: %s %s", cfg.Backend, phase)
		if err != nil || !bytes.Contains(out, []byte(marker)) {
			t.Fatalf("compatibility probe %s: %v\n%s", phase, err, out)
		}
		t.Log(marker)
	}

	// The same mock stays live across process boundaries. No catalog, route or
	// secret is re-seeded after the first upgrade.
	official, ts := newOfficialModelMock(t), newTSModelMock(t)
	compat("seed")
	m := fixture.open(t, false)
	cases := modelReleaseCases()
	infos, _ := m.List()
	if len(infos) != len(cases) {
		t.Fatalf("upgrade: got %d instances", len(infos))
	}
	ids := make(map[string]string)
	for _, info := range infos {
		ids[info.Name] = info.ID
		checkModelRelease(t, m, info, nil)
		releaseHistory(t, m, info, "upgrade")
		seedInstanceOfficialCatalog(t, m, info.ID, official.server.URL)
		graph := nativeInstanceGraph(t, m, info.ID)
		for id, enabled := range cases[info.Name] {
			releaseCheck(t, graph.Disable(id))
			if enabled {
				releaseCheck(t, graph.Enable(t.Context(), id))
			}
		}
		checkModelRelease(t, m, info, cases[info.Name])
	}
	// Stop the full release with TS actually providing model. A restart may
	// not turn ephemeral grants into an authorization for either provider.
	rt := m.instances[ids["router-off"]].runtime
	modelFixtureDefinition(t, m, rt, rt.assembly.lifecycle, ts.server.URL, modelFixturePluginID)
	request := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "ts-hello"}}}
	reply, err := rt.Engine.Models.Dialogue(5*time.Second).Chat(t.Context(), request)
	if err != nil || reply == nil || reply.Message.Content != "ts-reply" || ts.calls.Load() != 1 || official.calls.Load() != 0 {
		t.Fatalf("TS replacement before rollback: %v", err)
	}
	m.Close()
	compat("rollback")
	// Only the unchanged and two explicitly re-enabled instances may call.
	if official.calls.Load() != 3 || ts.calls.Load() != 1 {
		t.Fatalf("rollback requests: official=%d TS=%d", official.calls.Load(), ts.calls.Load())
	}
	cases["both-off"]["model-router"] = true // compatibility release changed only this switch
	m = fixture.open(t, false)
	infos, _ = m.List()
	if len(infos) != len(cases) {
		t.Fatalf("re-upgrade: got %d instances", len(infos))
	}
	for _, info := range infos {
		if ids[info.Name] != info.ID {
			t.Fatalf("re-upgrade: identity changed for %s", info.Name)
		}
		checkModelRelease(t, m, info, cases[info.Name])
		releaseHistory(t, m, info, "verify")
		checkReleaseCall(t, m, info)
	}
	if official.calls.Load() != 6 || ts.calls.Load() != 1 {
		t.Fatalf("re-upgrade requests: official=%d TS=%d", official.calls.Load(), ts.calls.Load())
	}
}
