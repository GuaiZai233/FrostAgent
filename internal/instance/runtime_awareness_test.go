package instance

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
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
		if rt == nil || rt.Scope.Context().Err() != nil || rt.Engine == nil || rt.Engine.Awareness == nil || rt.Engine.Awareness.Engine != rt.Engine || rt.Engine.Awareness.Module == nil {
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
		policy := rt.Engine.Awareness.Module
		if !policy.Allowed(target, noon) || policy.Candidates(nil)[target.SessionID] != target {
			t.Fatal("observed route or instance setting missing from native module")
		}
		peer := other.Engine.Awareness.Module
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

	// Fail the first candidate after constructing awareness. The real SQL reload
	// fallback rebuilds from previous settings and the retired route snapshot.
	build := m.buildRuntime
	injected := errors.New("failure after assembling awareness")
	var failedScope *runtimescope.Scope
	m.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		m.buildRuntime = build
		return buildRuntime(candidateHost(m, item, config, enabled), func(b *runtimeBuild) error {
			if err := configureLegacy(b); err != nil {
				return err
			}
			failedScope = b.Scope
			return injected
		})
	}
	item := m.instances[a.ID]
	item.op.Lock()
	err := m.reloadSQLRuntimeLocked(item, true, item.config.Snapshot())
	item.op.Unlock()
	if !errors.Is(err, injected) || failedScope == nil || failedScope.Context().Err() == nil {
		t.Fatalf("failed awareness candidate escaped rollback: %v", err)
	}
	fallback := check(a.ID)
	if after.Scope.Context().Err() == nil || fallback.Engine.Awareness.Module == after.Engine.Awareness.Module {
		t.Fatal("failed candidate did not yield a fresh fallback generation")
	}
	verify(fallback)
}
