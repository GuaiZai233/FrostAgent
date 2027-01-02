package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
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

func TestDialogueReviewInterrupted(t *testing.T) {
	for _, stage := range []security.WatchdogStage{security.StageToolArgument, security.StageToolResult, security.StageModelOutput} {
		t.Run(string(stage), func(t *testing.T) {
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
				if _, ok := RunContextFromContext(ctx); ok || runtimescope.FromContext(ctx) != nil {
					t.Error("classifier inherited private dialogue or instance state")
				}
				if input.Stage == stage {
					close(started)
					select {
					case <-ctx.Done():
					case <-release:
						t.Error("review outlived its interrupted turn")
					}
				}
				return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
			}})
			var calls, tools atomic.Int32
			e := &Engine{Security: controller, MaxIterations: 2, SessionManager: NewInactiveSessionManager(nil)}
			e.Provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				if calls.Add(1) == 1 && stage != security.StageModelOutput {
					return injectionCalls("probe"), nil
				}
				return finalInjection("unreviewed"), nil
			})
			e.ToolRegistry = map[string]ToolExecutor{"probe": injectionTool{"probe", func() (string, error) {
				tools.Add(1)
				return "prepared", nil
			}}}
			session := e.SessionManager.GetOrCreate("private:fixture")
			turn := session.ReserveSequenceTurn("sender", true, false)
			finished := make(chan AgentRunResult, 1)
			go func() {
				defer turn.Done()
				turn.Wait()
				messages, _, _ := session.PrepareTurnMessages(turn, "input", "input", nil)
				finished <- e.RunMessagesWithContext(messages, RunContext{Turn: turn, Epoch: turn.Epoch(), SessionID: session.ID(), ActorPlatform: "fixture", ActorUserID: "sender"})
			}()
			receiveInjection(t, started)
			next := session.ReserveSequenceTurn("sender", true, false)
			defer next.Done()
			timer := time.AfterFunc(time.Second, unblock)
			defer timer.Stop()
			out := receiveInjection(t, finished)
			next.Wait()
			wantTools := int32(0)
			if stage == security.StageToolResult {
				wantTools = 1
			}
			if !out.Silent || !errors.Is(out.Error, context.Canceled) || out.Content != "" || out.finalMessage != nil || calls.Load() != 1 || tools.Load() != wantTools {
				t.Fatalf("interrupted review: %+v calls=%d tools=%d", out, calls.Load(), tools.Load())
			}
		})
	}
}

func TestDialogueReviewCallerCancellation(t *testing.T) {
	const marker pluginlife.CallPathMarker = 81
	caller, cancel := context.WithTimeout(pluginlife.WithCallPathMarker(t.Context(), marker), 5*time.Second)
	defer cancel()
	deadline, _ := caller.Deadline()
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	var checked bool
	controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		checked = true
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) || !pluginlife.HasCallPathMarker(ctx, marker) {
			t.Error("lost caller deadline or recursion guard")
		}
		cancel() // Return before the asynchronously linked context necessarily observes cancellation.
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	e := &Engine{Security: controller, Provider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return finalInjection("stale"), nil
	})}
	out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "input"}}, RunContext{Context: caller, ActorPlatform: "fixture", ActorUserID: "sender"})
	if !checked || !out.Silent || !errors.Is(out.Error, context.Canceled) || out.Content != "" || out.finalMessage != nil {
		t.Fatalf("returned a draft after cancellation: %+v", out)
	}
}

func TestDialogueReviewPairCancellation(t *testing.T) {
	for _, stage := range []security.WatchdogStage{security.StageToolArgument, security.StageToolResult} {
		t.Run(string(stage), func(t *testing.T) {
			const marker pluginlife.CallPathMarker = 73
			ctx := pluginlife.WithCallPathMarker(t.Context(), marker)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			var canceled, sent bool
			controller.SetClassifier(&mockGateClassifier{fn: func(check context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
				if got, ok := check.Deadline(); !ok || !got.Equal(deadline) || !pluginlife.HasCallPathMarker(check, marker) {
					t.Error("lost the pair deadline or VM recursion guard")
				}
				if _, ok := RunContextFromContext(check); ok {
					t.Error("pair review inherited send authority")
				}
				if input.Stage == stage {
					cancel()
					canceled = errors.Is(check.Err(), context.Canceled)
				}
				return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
			}})
			e := &Engine{Security: controller, ToolRegistry: map[string]ToolExecutor{}}
			for _, name := range []string{"send_message", "send_sticker"} {
				e.ToolRegistry[name] = &structuredResultTool{staticTool: staticTool{name: name}, output: core.ToolExecutionResult{Content: "prepared", MessagePayload: `{"messages":[{"type":"plain","text":"fixture"}]}`}}
			}
			run := RunContext{ActorPlatform: "fixture", ActorUserID: "sender", SessionID: "pair", SendHook: func(string) error { sent = true; return nil }}
			request, _ := e.dialogueTools(WithRunContext(ctx, run), e.requestRegistry())
			call := func(name string) ToolCall {
				return ToolCall{ID: name, Function: ToolCallFunction{Name: name, Arguments: "{}"}}
			}
			_, _, err := (dialogueServices{engine: e}).deliverStickerPair(request, &run, call("send_message"), call("send_sticker"))
			if err != nil || !canceled || sent {
				t.Fatalf("pair review canceled=%t sent=%t err=%v", canceled, sent, err)
			}
		})
	}
}

// Exercise the ordinary loop with a real model dependency before the ordinary
// service operation is published. The test activation builds only one engine.
func registerReviewEngine(t *testing.T, graph *pluginlife.Manager, p AgentPlugin) func() *Engine {
	t.Helper()
	var current atomic.Pointer[Engine]
	d := p.Definition("test")
	d.Activate = func(_ context.Context, run *pluginlife.Run) error {
		e, err := p.newEngine(run)
		if err != nil {
			return err
		}
		current.Store(e)
		return agentservice.Provide(run, e.InstanceID, e.Security, e.Log(), e.prepareScheduled)
	}
	if err := graph.Register(t.Context(), d, true); err != nil || current.Load() == nil {
		t.Fatalf("agent activation: %v", err)
	}
	return current.Load
}

func TestDialogueReviewAgentRetirement(t *testing.T) {
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	defer scope.Cancel()
	graph := pluginlife.New(scope.Lifetime(), nil)
	defer graph.Close()
	model := &turnModelSession{model: "fixture-model"}
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
	}}, true); err != nil {
		t.Fatal(err)
	}
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if _, ok := RunContextFromContext(ctx); ok || input.Stage != security.StageModelOutput {
			t.Error("unexpected review stage or leaked private dialogue state")
		}
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
			t.Error("classifier missed agent teardown")
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	current := registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: controller})
	e := current()
	finished := make(chan AgentRunResult, 1)
	go func() {
		finished <- e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "input"}}, RunContext{ActorPlatform: "fixture", ActorUserID: "sender"})
	}()
	receiveInjection(t, started)
	timer := time.AfterFunc(time.Second, unblock)
	defer timer.Stop()
	if err := graph.Disable(AgentPluginID); err != nil {
		t.Fatal(err)
	}
	out := receiveInjection(t, finished)
	if !out.Silent || !errors.Is(out.Error, context.Canceled) || out.Content != "" || out.finalMessage != nil || scope.Lifetime().Err() != nil || model.calls.Load() != 1 {
		t.Fatalf("retired review: %+v lifetime=%v calls=%d", out, scope.Lifetime().Err(), model.calls.Load())
	}
	controller.SetClassifier(&mockGateClassifier{fn: func(context.Context, security.ClassificationInput) (security.ClassificationResult, error) {
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	if err := graph.Enable(t.Context(), AgentPluginID); err != nil {
		t.Fatal(err)
	}
	invoke := func(engine *Engine) AgentRunResult {
		return engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "new"}}, RunContext{ActorPlatform: "fixture", ActorUserID: "sender"})
	}
	if old := invoke(e); !old.Silent || !errors.Is(old.Error, pluginlife.ErrRetired) || old.Content != "" || model.calls.Load() != 1 {
		t.Fatalf("retired engine ran again: %+v", old)
	}
	if fresh := invoke(current()); current() == e || fresh.Error != nil || fresh.Content != model.model || model.calls.Load() != 2 {
		t.Fatalf("failed to recover: %+v", fresh)
	}
}

func TestDialogueReviewModelConsumers(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "shared"
		if separate {
			name = "separate"
		}
		t.Run(name, func(t *testing.T) {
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
			models := new(modelservice.Client)
			consumer := modelservice.LegacyConsumer("test", models)
			register(consumer)
			var calls, checks, captures atomic.Int32
			model := &scheduledSession{turnModelSession: turnModelSession{model: "fixture-model"}}
			model.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				caller, _ := pluginlife.ServiceCallerFromContext(ctx)
				if req.UsageModule == "security" {
					if caller.ConsumerID != consumer.ID {
						t.Errorf("wrong classifier caller %v", caller)
					}
					checks.Add(1)
					return textResponse(`{"category":"none","risk_level":"none","reason":"ok"}`), nil
				}
				if separate && caller.ConsumerID != AgentPluginID || !separate && caller.ConsumerID != consumer.ID {
					t.Errorf("wrong dialogue caller %v", caller)
				}
				if calls.Add(1) == 1 {
					return injectionCalls("probe"), nil
				}
				if last := req.Messages[len(req.Messages)-1]; last.Role != core.RoleTool || !strings.Contains(injectionText(req), "reviewed value") {
					t.Errorf("lost reviewed tool reply: %+v", last)
				}
				return finalInjection("finished"), nil
			}
			register(pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
				return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { captures.Add(1); return model, nil })
			}})
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			controller.SetClassifier(security.NewLLMClassifier(models.Dialogue(time.Second), modelservice.Name, time.Second))
			var e *Engine
			if separate {
				e = registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: controller})()
			} else {
				e = &Engine{Scope: scope, Security: controller, Models: models, Provider: models.Dialogue(time.Second)}
			}
			e.MaxIterations = 2
			e.ToolRegistry = map[string]ToolExecutor{"probe": injectionTool{"probe", func() (string, error) { return "reviewed value", nil }}}
			out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "probe"}}, RunContext{ActorPlatform: "fixture", ActorUserID: "sender"})
			if out.Error != nil || out.Content != "finished" || calls.Load() != 2 || checks.Load() != 3 || !separate && captures.Load() != 3 {
				t.Fatalf("result=%+v chats=%d reviews=%d snapshots=%d", out, calls.Load(), checks.Load(), captures.Load())
			}
		})
	}
}
