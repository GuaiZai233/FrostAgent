//go:build plugins

package instance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestPluginAgentGateWithoutEngine(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeModels(b)
		return nil
	})
	id := create(t, m, "agent-checkpoints").ID
	var official, community atomic.Int32
	endpoint := func(key, risk string, calls *atomic.Int32) string {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var q struct {
				Messages []struct{ Content string }
			}
			if r.Header.Get("Authorization") != "Bearer "+key || json.NewDecoder(r.Body).Decode(&q) != nil || len(q.Messages) != 2 || !strings.Contains(q.Messages[1].Content, "<content>") {
				t.Error("unexpected classification request or credential")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			result := fmt.Sprintf(`{"category":"prompt_injection","risk_level":%q,"reason":"diagnostic-only"}`, risk)
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`, result)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	seedInstanceOfficialCatalog(t, m, id, endpoint(modelFixtureOfficialKey, "high", &official))
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt.Engine != nil || rt.classifier == nil {
		t.Fatal("expected an instance classifier without an official agent")
	}
	rt.security.SetMode(security.ControlModeAggressive)
	graph := rt.assembly.lifecycle
	gate := agentservice.NewGate(rt.security, rt.Scope.Log(), security.Principal{Platform: "fixture", UserID: "fixture-actor"}, id, "fixture-session", false)
	const raw = "private-draft"
	filtered := security.SanitizedMessageForCategory(security.RiskCategoryPromptInjection)
	checkReply := func(wantBlock bool) {
		t.Helper()
		text, blocked := gate.ReviewReply(t.Context(), raw)
		if blocked != wantBlock || strings.Contains(text, raw) || strings.Contains(text, "diagnostic-only") {
			t.Fatalf("unexpected reply %q, blocked=%t", text, blocked)
		}
		if blocked && !strings.Contains(text, "安全审查拦截：模型输出已拦截") || !blocked && text != filtered {
			t.Fatalf("expected policy action, not a classifier outage: %q", text)
		}
	}
	checkReply(false)
	if got := gate.ReviewArguments(t.Context(), "fixture_tool", raw); !got.Rejected || got.Replacement == "" || strings.Contains(got.Replacement, raw) {
		t.Fatalf("tool arguments not rejected: %+v", got)
	}
	if got := gate.ReviewResult(t.Context(), "fixture_tool", raw); !got.Rejected || got.Replacement != filtered {
		t.Fatalf("unreviewed tool result: %+v", got)
	}
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	if d := gate.Evaluate(t.Context(), security.StageModelOutput, security.SourceModelOutput, raw, ""); !d.IsFailure || d.Action != security.WatchdogBlock {
		t.Fatalf("missing model should fail closed: %+v", d)
	}
	modelFixtureDefinition(t, m, rt, graph, endpoint(modelFixtureTSKey, "critical", &community), modelFixturePluginID)
	checkReply(true)
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	checkReply(false)
	if requests, tokens := modelUsageTotals(t, rt); official.Load() != 4 || community.Load() != 1 || requests != 5 || tokens != 15 {
		t.Fatalf("unexpected classification usage: official=%d community=%d requests=%d tokens=%d", official.Load(), community.Load(), requests, tokens)
	}
}
