package instance

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
)

func TestNativeAwarenessGenerationAndIsolation(t *testing.T) {
	m := testManager(t)
	a, b := create(t, m, "awareness-a"), create(t, m, "awareness-b")
	for _, info := range []Info{a, b} {
		if err := m.Enable(info.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string) *Runtime {
		t.Helper()
		rt := m.instances[id].runtime
		if rt == nil || rt.Scope.Context().Err() != nil || rt.Engine.Awareness == nil || rt.assembly.services.awareness == nil || rt.Engine.Awareness.Module != rt.assembly.services.awareness {
			t.Fatal("runtime did not bind its own native awareness module")
		}
		return rt
	}
	before, other := check(a.ID), check(b.ID)
	target := llm.AwarenessTargetFor("qq", "private", "fixture-observed")
	target.AdapterID = "onebot"
	before.Engine.Awareness.Observe(target)
	if err := before.Scope.Config.Update(proactive.AwarenessEnabled, "true", false); err != nil {
		t.Fatal(err)
	}
	noon := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.Local)
	verify := func(rt *Runtime) {
		t.Helper()
		policy := rt.assembly.services.awareness
		if !policy.Allowed(target, noon) || policy.Candidates(nil)[target.SessionID] != target {
			t.Fatal("observed route or instance setting missing from native module")
		}
		peer := other.assembly.services.awareness
		if policy == peer || peer.Allowed(target, noon) || len(peer.Candidates(nil)) != 0 || check(b.ID) != other {
			t.Fatal("another instance inherited the route, settings or lifecycle")
		}
	}
	verify(before)
	resp := applySettingsDraft(m, a.ID, `{"updates":[{"key":"AGENT_MAX_ITERATIONS","value":"60"}]}`)
	if resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}
	after := check(a.ID)
	if before.Scope.Context().Err() == nil || before.Engine.Awareness.Module == after.Engine.Awareness.Module {
		t.Fatal("reload retained the prior generation")
	}
	late := target
	late.AdapterID = "retired-adapter"
	before.Engine.Awareness.Observe(late)
	verify(after)

	// Reject an incomplete native contribution, then allow the real SQL reload
	// fallback to rebuild from previous settings and the retired route snapshot.
	build := m.buildRuntime
	m.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		m.buildRuntime = build
		modules := builtinRuntimeModules()
		for n := range modules {
			if modules[n].Name == "awareness" {
				modules[n].Init = func(RuntimeDependencies) (RuntimeContribution, error) { return RuntimeContribution{}, nil }
			}
		}
		return buildRuntimeWithModules(candidateHost(m, item, config, enabled), modules)
	}
	item := m.instances[a.ID]
	item.op.Lock()
	err := m.reloadSQLRuntimeLocked(item, true, item.config.Snapshot())
	item.op.Unlock()
	if err == nil || !strings.Contains(err.Error(), "runtime module awareness") {
		t.Fatalf("missing module was not rejected at its producer: %v", err)
	}
	fallback := check(a.ID)
	if after.Scope.Context().Err() == nil || fallback.Engine.Awareness.Module == after.Engine.Awareness.Module {
		t.Fatal("failed candidate did not yield a fresh fallback generation")
	}
	verify(fallback)
}
