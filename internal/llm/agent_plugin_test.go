package llm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

type scheduledSession struct {
	turnModelSession
	chat func(context.Context, core.ChatRequest) (*core.ChatResponse, error)
}

func (s *scheduledSession) Chat(ctx context.Context, _ modelservice.Workload, req core.ChatRequest, _ time.Duration, _ func(context.Context, string) error) (*core.ChatResponse, error) {
	return s.chat(ctx, req)
}

func TestScheduledAgentClassifierSnapshot(t *testing.T) {
	ctx := t.Context()
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	defer scope.Cancel()
	graph := pluginlife.New(scope.Lifetime(), nil)
	defer graph.Close()
	register := func(d pluginlife.Definition) {
		t.Helper()
		if err := graph.Register(ctx, d, true); err != nil {
			t.Fatal(err)
		}
	}
	var models modelservice.Client
	consumer := modelservice.LegacyConsumer("test", &models)
	register(consumer)
	var snapshots, reviews, dialogues atomic.Int32
	session := &scheduledSession{turnModelSession: turnModelSession{model: "fixture-model"}}
	session.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		caller, _ := pluginlife.ServiceCallerFromContext(ctx)
		if req.UsageModule == "security" {
			if caller.ConsumerID != consumer.ID {
				t.Errorf("classifier borrowed the agent's model grant: %+v", caller)
			}
			reviews.Add(1)
			return textResponse(`{"category":"none","risk_level":"none","reason":"clean"}`), nil
		}
		if dialogues.Add(1) == 2 && caller.ConsumerID != AgentPluginID {
			t.Error("plugin used the legacy grant")
		}
		return textResponse("forecast"), nil
	}
	register(pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) {
				snapshots.Add(1)
				return session, nil
			})
		},
	})
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	controller.SetClassifier(security.NewLLMClassifier(models.Dialogue(time.Second), modelservice.Name, time.Second))
	input := agentservice.ScheduledInput{TaskID: "task", Instruction: "weather", Preview: true}
	legacy := &Engine{Scope: scope, InstanceID: scope.InstanceID(), Models: &models, Provider: models.Dialogue(time.Second), Security: controller}
	out, err := legacy.RunScheduledAgent(ctx, input)
	if err != nil || out.Output != "forecast" || reviews.Load() != 2 || snapshots.Load() != 1 {
		t.Errorf("legacy turn: result=%+v err=%v reviews=%d snapshots=%d", out, err, reviews.Load(), snapshots.Load())
	}
	var client agentservice.Client
	register(AgentPlugin{Scope: scope, Security: controller}.Definition("test"))
	register(agentservice.LegacyConsumer("test", &client))
	out, err = client.RunScheduledAgent(ctx, input)
	if err != nil || out.Output != "forecast" || reviews.Load() != 4 || dialogues.Load() != 2 {
		t.Fatalf("plugin turn: result=%+v err=%v reviews=%d dialogues=%d", out, err, reviews.Load(), dialogues.Load())
	}
}

func TestAgentPluginRetiresScheduledToolTurn(t *testing.T) {
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	defer scope.Cancel()
	graph := pluginlife.New(scope.Lifetime(), nil)
	defer graph.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var client agentservice.Client
	register := func(d pluginlife.Definition) {
		t.Helper()
		if err := graph.Register(ctx, d, true); err != nil {
			t.Fatal(err)
		}
	}
	register(agentservice.LegacyConsumer("test", &client))
	register(AgentPlugin{Scope: scope, Security: security.NewController(t.TempDir())}.Definition("test"))
	if status, ok := graph.Status(AgentPluginID); !ok || status.State != pluginlife.Waiting {
		t.Fatalf("missing model: %+v", status)
	}
	var requests, queries atomic.Int32
	var firstGeneration atomic.Uint64
	entered := make(chan struct{})
	session := &scheduledSession{turnModelSession: turnModelSession{model: "fixture-model"}}
	session.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		caller, ok := pluginlife.ServiceCallerFromContext(ctx)
		if !ok || caller.ConsumerID != AgentPluginID || req.Model != session.model || len(req.Tools) != 2 || req.Tools[1].Name != "weather" {
			t.Errorf("incorrect model consumer or tools: %+v, %v", caller, req.Tools)
		}
		switch requests.Add(1) {
		case 1:
			firstGeneration.Store(caller.ConsumerGeneration)
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{scheduledCall("q", "weather")}}, Usage: &core.Usage{TotalTokens: 11}}, nil
		case 2:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != core.RoleTool || last.Content != "rain" || last.ToolCallID != "q" || firstGeneration.Load() != caller.ConsumerGeneration {
				t.Error("lost tool result or switched generations")
			}
			close(entered)
			<-ctx.Done()
			// A completed provider ignored cancellation. Count the tokens, but
			// never expose the late answer or issue another model request.
			return &core.ChatResponse{Message: core.ChatMessage{Content: "late"}, Usage: &core.Usage{PromptTokens: 3, CompletionTokens: 4}}, nil
		default:
			if caller.ConsumerGeneration == firstGeneration.Load() || len(req.Messages) != 2 {
				t.Error("new turn reused the retired agent or its transcript")
			}
			return textResponse("fresh"), nil
		}
	}
	register(pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return session, nil })
		},
	})
	input := agentservice.ScheduledInput{TaskID: "task", Instruction: "weather", Tools: []agentservice.ScheduledTool{{
		Definition: core.Tool{Name: "weather"}, Call: func(context.Context, string) (string, error) {
			queries.Add(1)
			return "rain", nil
		},
	}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := client.RunScheduledAgent(ctx, input)
		if !errors.Is(err, pluginlife.ErrRetired) || out != (agentservice.ScheduledResult{Model: session.model, Usage: 18}) {
			t.Errorf("late result=%+v err=%v", out, err)
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := graph.Disable(AgentPluginID); err != nil {
		t.Fatal(err)
	}
	<-done
	if scope.Lifetime().Err() != nil || requests.Load() != 2 || queries.Load() != 1 {
		t.Fatalf("unexpected teardown: requests=%d queries=%d", requests.Load(), queries.Load())
	}
	if err := graph.Enable(ctx, AgentPluginID); err != nil {
		t.Fatal(err)
	}
	if out, err := client.RunScheduledAgent(ctx, input); err != nil || out.Output != "fresh" || requests.Load() != 3 || queries.Load() != 1 {
		t.Fatalf("recovery: result=%+v err=%v requests=%d queries=%d", out, err, requests.Load(), queries.Load())
	}
}
