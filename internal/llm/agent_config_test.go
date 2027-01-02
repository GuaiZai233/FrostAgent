package llm

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type agentBindingSession struct {
	turnModelSession
	caller   pluginlife.ServiceCaller
	workload modelservice.Workload
	timeout  time.Duration
}

func (s *agentBindingSession) Chat(ctx context.Context, w modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	s.caller, _ = pluginlife.ServiceCallerFromContext(ctx)
	s.workload, s.timeout = w, timeout
	return s.turnModelSession.Chat(ctx, w, req, timeout, emit)
}

func configuredAgent(t *testing.T, id string, values map[string]string) (*pluginlife.Manager, func() *Engine, *agentBindingSession) {
	t.Helper()
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range values {
		if err := config.Update(k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	scope := runtimescope.New(config, nil, nil)
	scope.SetInstanceID(id)
	graph := pluginlife.New(scope.Lifetime(), nil)
	t.Cleanup(func() {
		scope.Cancel()
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
		scope.Wait()
	})
	s := new(agentBindingSession)
	s.model = id + "-model"
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return s, nil })
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	return graph, registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: security.NewController(t.TempDir())}), s
}

func TestAgentPluginInstanceSettings(t *testing.T) {
	settings := func(main, child, timeout string) map[string]string {
		return map[string]string{"AGENT_MAX_ITERATIONS": main, "SUBAGENT_MAX_ITERATIONS": child, "SUBAGENT_RUN_TIMEOUT": timeout}
	}
	graph, current, _ := configuredAgent(t, "first", settings(" 7 ", "3", "41s"))
	_, other, _ := configuredAgent(t, "second", nil)
	check := func(e *Engine, id string, main, child int, timeout time.Duration) {
		t.Helper()
		wantChild := child
		if wantChild == 0 {
			wantChild = 9
		}
		if e.InstanceID != id || e.MaxIterations != main || e.EffectiveMaxIterations() != main || e.SubagentMaxIterations != child || e.subagentMaxIterations(subagent.Definition{MaxIterations: 9}) != wantChild || e.SubagentRunTimeout != timeout || e.subagentRunTimeout() != timeout {
			t.Errorf("instance=%s main=%d child=%d timeout=%s", e.InstanceID, e.MaxIterations, e.SubagentMaxIterations, e.SubagentRunTimeout)
		}
	}
	first := current()
	check(first, "first", 7, 3, 41*time.Second)
	check(other(), "second", DefaultMaxIterations, 0, DefaultSubagentRunTimeout)
	for key, value := range settings("-1", "invalid", "0s") {
		if err := first.Config.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	check(first, "first", 7, 3, 41*time.Second)
	if err := graph.Disable(AgentPluginID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), AgentPluginID); err != nil {
		t.Fatal(err)
	}
	if first == current() {
		t.Fatal("reused retired engine")
	}
	check(current(), "first", DefaultMaxIterations, 0, DefaultSubagentRunTimeout)
	if err := graph.Disable("fixture-model"); err != nil {
		t.Fatal(err)
	}
	if status, ok := graph.Status(AgentPluginID); !ok || status.State != pluginlife.Waiting {
		t.Fatal("agent did not wait for model")
	}
	for key, value := range settings("11", "2", "2m") {
		if err := first.Config.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := graph.Enable(t.Context(), "fixture-model"); err != nil {
		t.Fatal(err)
	}
	check(current(), "first", 11, 2, 2*time.Minute)
	check(other(), "second", DefaultMaxIterations, 0, DefaultSubagentRunTimeout)
}

func TestAgentPluginModelBindings(t *testing.T) {
	graph, current, s := configuredAgent(t, "fixture", nil)
	check := func(e *Engine, active bool) {
		t.Helper()
		provider, _ := graph.Status("fixture-model")
		for _, tc := range []struct {
			p       core.LLMProvider
			w       modelservice.Workload
			timeout time.Duration
		}{
			{e.Provider, modelservice.WorkloadDialogue, 120 * time.Second},
			{e.SubagentProvider, modelservice.WorkloadSubagent, 120 * time.Second},
			{e.VisionProvider, modelservice.WorkloadVision, 120 * time.Second},
			{e.MediaProvider, modelservice.WorkloadMedia, 180 * time.Second},
		} {
			if tc.p == nil {
				t.Errorf("unbound workload %s", tc.w)
				continue
			}
			before := s.calls.Load()
			out, err := tc.p.Chat(t.Context(), core.ChatRequest{Model: s.model, Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "fixture"}}})
			if !active {
				if !errors.Is(err, pluginlife.ErrRetired) || out != nil || s.calls.Load() != before {
					t.Errorf("old %s reached service: %v", tc.w, err)
				}
				continue
			}
			if err != nil || out == nil || out.Message.Content != s.model || s.calls.Load() != before+1 || s.caller.ConsumerID != AgentPluginID || s.caller.ConsumerGeneration != e.agentRun.Generation || s.caller.ProviderID != provider.ID || s.caller.ProviderGeneration != provider.Generation || s.workload != tc.w || s.timeout != tc.timeout {
				t.Errorf("%s: caller=%+v workload=%s timeout=%s err=%v", tc.w, s.caller, s.workload, s.timeout, err)
			}
		}
	}
	check(current(), true)
	for _, id := range []string{AgentPluginID, "fixture-model"} {
		old := current()
		if err := graph.Disable(id); err != nil {
			t.Fatal(err)
		}
		check(old, false)
		if err := graph.Enable(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if old == current() || old.agentRun.Generation == current().agentRun.Generation {
			t.Fatal("activation did not create a new model consumer")
		}
		check(old, false)
		check(current(), true)
	}
}
