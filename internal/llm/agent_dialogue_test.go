package llm

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func dialogueFixture(t *testing.T, p AgentPlugin, session modelservice.Session) (*pluginlife.Manager, *agentservice.Client, agentservice.DialogueInput) {
	t.Helper()
	graph, client, input, _ := dialogueModelFixture(t, p, session)
	return graph, client, input
}

func dialogueModelFixture(t *testing.T, p AgentPlugin, session modelservice.Session) (*pluginlife.Manager, *agentservice.Client, agentservice.DialogueInput, *pluginlife.Run) {
	t.Helper()
	p.Scope.SetInstanceID("fixture")
	graph := pluginlife.New(p.Scope.Lifetime(), nil)
	t.Cleanup(func() {
		p.Scope.Cancel()
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
		p.Scope.Wait()
	})
	register := func(def pluginlife.Definition) {
		t.Helper()
		if err := graph.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	client := new(agentservice.Client)
	register(agentservice.LegacyConsumer("test", client))
	register(p.Definition("test"))
	input := agentservice.DialogueInput{SessionID: "private:fixture", Text: "question", Actor: security.Principal{Platform: "fixture", UserID: "actor"}, Scope: modelservice.Scope{Platform: "fixture"}}
	if out := client.Dialogue(t.Context(), input, nil); !errors.Is(out.Error, pluginlife.ErrRetired) {
		t.Fatal("missing model was bypassed")
	}
	var model *pluginlife.Run
	register(pluginlife.Definition{ID: "dialogue-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		model = run
		return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return session, nil })
	}})
	return graph, client, input, model
}

func TestAgentPluginDialogueModelRetiresDuringOutput(t *testing.T) {
	for _, size := range []int{2048, 6144} {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		p := AgentPlugin{Scope: runtimescope.New(nil, nil, nil), Security: security.NewController(t.TempDir())}
		s := &admissionSession{respond: func(out *core.ChatResponse) { out.Message.Content = strings.Repeat("a", size) }}
		s.model = "fixture-model"
		graph, client, in, model := dialogueModelFixture(t, p, s)
		// Model cancellation precedes detaching its dependents. Exercise the
		// interval when the outer service still appears to be available.
		for range 4096 {
			_, stop := context.WithCancel(model.Context())
			t.Cleanup(stop)
		}
		done := model.Context().Done()
		stopped := make(chan error, 1)
		chunks := 0
		out := client.Dialogue(ctx, in, func(context.Context, string) error {
			chunks++
			if chunks == 1 {
				go func() { stopped <- graph.Disable("dialogue-model") }()
				select {
				case <-done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
		if chunks != 1 || !out.Silent || out.Error == nil || out.Content != "" || out.Usage.TotalTokens != 3 {
			t.Errorf("size=%d chunks=%d bytes=%d err=%v usage=%+v", size, chunks, len(out.Content), out.Error, out.Usage)
		}
		select {
		case err := <-stopped:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Error("model stop did not finish")
		}
		cancel()
	}
}

func TestAgentPluginDialogueTerminals(t *testing.T) {
	cfg, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update("AGENT_MAX_ITERATIONS", "1", false); err != nil {
		t.Fatal(err)
	}
	p := AgentPlugin{Scope: runtimescope.New(cfg, nil, nil), Security: security.NewController(t.TempDir())}
	modelErr := errors.New("synthetic provider failure")
	s := &scheduledSession{turnModelSession: turnModelSession{model: "dialogue"}}
	s.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		switch {
		case transcriptContains(req.Messages, "silence"):
			return textResponse(AssistantSilentMarker), nil
		case transcriptContains(req.Messages, "exhaust"):
			return injectionCalls("missing"), nil
		default:
			return nil, modelErr
		}
	}
	_, c, in := dialogueFixture(t, p, s)
	for _, message := range []string{"silence", "exhaust", "failure"} {
		in.Text = message
		out := c.Dialogue(t.Context(), in, func(context.Context, string) error { t.Error("non-answer streamed"); return nil })
		if out.Content != "" {
			t.Error("non-answer returned as answer")
		}
		switch message {
		case "silence":
			if !out.Silent || out.Error != nil {
				t.Errorf("lost silence: %+v", out)
			}
		case "exhaust":
			if !errors.Is(out.Error, agentservice.ErrMaxIterationsReached) || out.LLMFailed {
				t.Errorf("lost iteration limit: %+v", out)
			}
		case "failure":
			if !errors.Is(out.Error, modelservice.ErrFailed) || strings.Contains(out.Error.Error(), modelErr.Error()) || !out.LLMFailed {
				t.Errorf("lost model failure: %+v", out)
			}
		}
	}
}

func TestAgentPluginDialogueSwitch(t *testing.T) {
	ctx := t.Context()
	p := AgentPlugin{Scope: runtimescope.New(nil, nil, nil), Security: security.NewController(t.TempDir())}
	s := &scheduledSession{turnModelSession: turnModelSession{model: "dialogue"}}
	var official atomic.Int32
	s.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		caller, ok := pluginlife.ServiceCallerFromContext(ctx)
		if !ok || caller.ConsumerID != AgentPluginID || req.Route.Platform != "fixture" || !transcriptContains(req.Messages, "question") {
			t.Error("lost caller, route or input")
		}
		official.Add(1)
		return textResponse("official"), nil
	}
	graph, c, in := dialogueFixture(t, p, s)
	call := func(want string) {
		t.Helper()
		var text strings.Builder
		out := c.Dialogue(ctx, in, func(ctx context.Context, chunk string) error {
			if _, ok := RunContextFromContext(ctx); ok || runtimescope.FromContext(ctx) != nil {
				t.Error("engine authority crossed service boundary")
			}
			text.WriteString(chunk)
			return nil
		})
		if out.Error != nil || out.Content != want || text.String() != want {
			t.Fatalf("want %q got %+v stream=%q", want, out, text.String())
		}
	}
	call("official")
	if err := graph.Disable(AgentPluginID); err != nil {
		t.Fatal(err)
	}
	if out := c.Dialogue(ctx, in, nil); !errors.Is(out.Error, pluginlife.ErrRetired) {
		t.Fatal("disabled provider was reused")
	}
	if err := graph.Register(ctx, pluginlife.Definition{ID: "alternative", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{agentservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		return agentservice.ProvideDialogue(run, "fixture", p.Security, nil, func(ctx context.Context, turn agentservice.DialogueTurn) agentservice.Delivery {
			text, blocked := turn.ReviewReply(ctx, "alternative: "+turn.Text)
			return agentservice.Delivery{Content: text, OutputBlocked: blocked}
		}, nil, run.Active)
	}}, true); err != nil {
		t.Fatal(err)
	}
	if err := graph.Disable("dialogue-model"); err != nil {
		t.Fatal(err)
	}
	call("alternative: question")
	if _, err := c.RunScheduledAgent(ctx, agentservice.ScheduledInput{TaskID: "task", Instruction: "question"}); !errors.Is(err, pluginlife.ErrOperation) {
		t.Fatal("inherited official scheduled operation")
	}
	if err := graph.Disable("alternative"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(ctx, "dialogue-model"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(ctx, AgentPluginID); err != nil {
		t.Fatal(err)
	}
	call("official")
	if official.Load() != 2 {
		t.Fatalf("official calls=%d", official.Load())
	}
}

func TestAgentPluginDialogueConcurrentCancellation(t *testing.T) {
	for _, stop := range []string{"caller", agentservice.ConsumerID, AgentPluginID, "dialogue-model"} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			p := AgentPlugin{Scope: runtimescope.New(nil, nil, nil), Security: security.NewController(t.TempDir())}
			s := &scheduledSession{turnModelSession: turnModelSession{model: "dialogue"}}
			started := make(chan struct{})
			s.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if transcriptContains(req.Messages, "blocking") {
					close(started)
					<-ctx.Done()
					return textResponse("late"), nil
				}
				return textResponse("fresh"), nil
			}
			graph, c, in := dialogueFixture(t, p, s)
			first := in
			first.Text = "blocking"
			result := make(chan agentservice.Delivery, 1)
			go func() {
				result <- c.Dialogue(ctx, first, func(context.Context, string) error { t.Error("late output"); return nil })
			}()
			receiveInjection(t, started)
			in.SessionID = "private:second"
			if got := c.Dialogue(ctx, in, nil); got.Error != nil || got.Content != "fresh" {
				t.Fatalf("second session: %+v", got)
			}
			if stop == "caller" {
				cancel()
			} else if err := graph.Disable(stop); err != nil {
				t.Fatal(err)
			}
			out := receiveInjection(t, result)
			if out.Error == nil || out.Content != "" || !out.Silent {
				t.Fatalf("canceled: %+v", out)
			}
			if stop != "caller" {
				if err := graph.Enable(ctx, stop); err != nil {
					t.Fatal(err)
				}
			}
			if got := c.Dialogue(t.Context(), in, nil); got.Error != nil || got.Content != "fresh" {
				t.Fatalf("recovered: %+v", got)
			}
		})
	}
}
