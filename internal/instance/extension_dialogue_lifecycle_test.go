//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func dialogueWithTestModel(t *testing.T, chat func(context.Context, core.ChatRequest) *core.ChatResponse) (*Runtime, *agentservice.Client, AgentExtensionAdapterConfig) {
	t.Helper()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(*runtimeBuild) error { return nil })
	id := create(t, m, "dialogue-lifetime").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	cfg := dialogueAgentFixture(t, id, nil)
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: "dialogue-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) {
				return &taskModel{consumer: cfg.Identity.PluginID, chat: chat}, nil
			})
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterControlledAgent(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	client := new(agentservice.Client)
	if err := graph.Register(t.Context(), agentservice.LegacyConsumer("test", client), true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	return rt, client, cfg
}

func dialogueRequestFor(group string) agentservice.DialogueInput {
	return agentservice.DialogueInput{
		SessionID: adapterFixtureSession, Text: "request-" + group,
		Actor: security.Principal{Platform: "fixture", UserID: "fixture-actor"},
		Scope: modelservice.Scope{Platform: "fixture", GroupID: group},
	}
}

func TestPluginDialogueTypeScriptLifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	entered := make(chan string, 1)
	var requests atomic.Int32
	rt, client, cfg := dialogueWithTestModel(t, func(call context.Context, req core.ChatRequest) *core.ChatResponse {
		requests.Add(1)
		group := req.Route.GroupID
		if len(req.Messages) != 2 || req.Messages[1].Content != "request-"+group {
			t.Error("unexpected dialogue history")
		}
		switch group {
		case "fresh":
			return taskAnswer("fresh")
		case "stream":
			return taskAnswer(strings.Repeat("z", 3000))
		case "long":
			entered <- group
			select {
			case <-time.After(4 * time.Second):
				return taskAnswer("slow")
			case <-call.Done():
				t.Error("model wait charged against JS budget")
			}
		default:
			entered <- group
			select {
			case <-call.Done():
			case <-ctx.Done():
				t.Error("provider did not receive cancellation")
			}
		}
		return taskAnswer("late")
	})
	graph := rt.assembly.lifecycle
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, phase := range []string{"long", "cancel", "agent", "model", "revoke", "stream"} {
		grant := pluginpoc.CapabilityIdentity(cfg.Identity)
		grant.Generation = adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Active).Generation
		call, stop := context.WithCancel(ctx)
		var chunks atomic.Int32
		done := make(chan agentservice.Delivery, 1)
		go func() {
			done <- client.Dialogue(call, dialogueRequestFor(phase), func(write context.Context, chunk string) error {
				if chunks.Add(1) == 1 && phase == "stream" {
					entered <- phase
					<-write.Done()
				}
				return nil
			})
		}()
		select {
		case got := <-entered:
			if got != phase {
				t.Fatalf("entered %s, want %s", got, phase)
			}
		case out := <-done:
			stop()
			t.Fatalf("%s ended early: %+v", phase, out)
		case <-ctx.Done():
			stop()
			t.Fatal(ctx.Err())
		}
		restart := ""
		switch phase {
		case "long":
			// A queued turn must be able to time out independently of the active VM.
			queued, release := context.WithTimeout(ctx, 200*time.Millisecond)
			out := client.Dialogue(queued, dialogueRequestFor("queued"), nil)
			release()
			if !errors.Is(out.Error, context.DeadlineExceeded) || out.Content != "" || requests.Load() != 1 {
				t.Fatalf("queued: %+v requests=%d", out, requests.Load())
			}
		case "cancel":
			stop()
		case "agent":
			restart = cfg.Identity.PluginID
			must(graph.Disable(restart))
		case "model":
			restart = "dialogue-model"
			must(graph.Disable(restart))
			adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Waiting)
		case "revoke", "stream":
			if !cfg.Gate.Revoke(grant) {
				t.Fatal("missing active grant")
			}
		}
		select {
		case out := <-done:
			stop()
			if phase == "long" {
				if out.Content != "slow" || out.Error != nil || chunks.Load() != 1 {
					t.Fatalf("long: %+v", out)
				}
				continue
			}
			if !out.Silent || out.Content != "" || out.Error == nil || phase == "cancel" && !errors.Is(out.Error, context.Canceled) {
				t.Fatalf("%s: %+v", phase, out)
			}
			if phase == "stream" {
				if chunks.Load() != 1 || out.Usage.PromptTokens != 3 || out.Usage.CompletionTokens != 4 {
					t.Fatalf("lost usage or sent retired chunks: %+v chunks=%d", out, chunks.Load())
				}
			} else if chunks.Load() != 0 {
				t.Fatal("late chunk")
			}
		case <-ctx.Done():
			stop()
			t.Fatal(ctx.Err())
		}
		if phase == "revoke" || phase == "stream" {
			if out := client.Dialogue(ctx, dialogueRequestFor("fresh"), nil); !errors.Is(out.Error, pluginlife.ErrRetired) {
				t.Fatalf("revoked grant admitted: %+v", out)
			}
			restart = cfg.Identity.PluginID
			must(graph.Disable(restart))
		}
		if restart != "" {
			must(graph.Enable(ctx, restart))
			adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
			if adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Active).Generation == grant.Generation || cfg.Gate.Revoke(grant) {
				t.Fatal("reused retired grant")
			}
		}
		if out := client.Dialogue(ctx, dialogueRequestFor("fresh"), nil); out.Content != "fresh" || out.Error != nil {
			t.Fatalf("after %s: %+v", phase, out)
		}
	}
}

func attachDialogueTool(t *testing.T, rt *Runtime, opts adapterConsumerOptions) *adapterCapabilityHandler {
	t.Helper()
	graph := rt.assembly.lifecycle
	adapterRegisterProvider(t, rt, graph)
	h := &adapterCapabilityHandler{}
	opts.pluginID = "dialogue-tools"
	opts.granted = []string{"fixture.notes"}
	def := adapterConsumerDefinition(t, rt, rt.Scope, pluginpoc.NewCapabilityGate(h), opts)
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, def.ID, pluginlife.Active)
	return h
}

func TestPluginDialogueTypeScriptIterationLimit(t *testing.T) {
	var calls atomic.Int32
	rt, client, cfg := dialogueWithTestModel(t, func(_ context.Context, _ core.ChatRequest) *core.ChatResponse {
		calls.Add(1)
		out := taskQuery("again")
		out.Message.ToolCalls[0].Function = core.ToolCallFunction{Name: "fixture_transform", Arguments: `{"text":"again"}`}
		return out
	})
	attachDialogueTool(t, rt, adapterConsumerOptions{})
	graph := rt.assembly.lifecycle
	if err := graph.Disable(cfg.Identity.PluginID); err != nil {
		t.Fatal(err)
	}
	if err := rt.Scope.Config.Update("AGENT_MAX_ITERATIONS", "2", false); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), cfg.Identity.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	out := client.Dialogue(t.Context(), dialogueRequestFor("limit"), nil)
	if !errors.Is(out.Error, agentservice.ErrMaxIterationsReached) || !out.Silent || out.Content != "" || calls.Load() != 2 || out.Usage.TotalTokens != 10 {
		t.Fatalf("exhausted: %+v calls=%d", out, calls.Load())
	}
}

func TestPluginDialogueTypeScriptConcurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var calls atomic.Int32
	rt, client, _ := dialogueWithTestModel(t, func(_ context.Context, req core.ChatRequest) *core.ChatResponse {
		calls.Add(1)
		group := req.Route.GroupID
		if len(req.Messages) < 2 || req.Messages[1].Content != "request-"+group {
			t.Error("mixed input")
		}
		signature := `"private-` + group + `"`
		if len(req.Messages) == 2 {
			out := taskQuery("shared-id")
			out.Message.ProviderState = &core.ProviderState{Content: json.RawMessage(signature)}
			out.Message.ToolCalls[0].Function = core.ToolCallFunction{Name: "fixture_transform", Arguments: `{"text":"` + group + `"}`}
			return out
		}
		if len(req.Messages) != 4 || req.Messages[2].ProviderState == nil || string(req.Messages[2].ProviderState.Content) != signature || req.Messages[3].ToolCallID != "shared-id" || !strings.Contains(fmt.Sprint(req.Messages[3].Content), "["+group+"]") {
			t.Error("mixed signature or tool result")
		}
		return taskAnswer("answer-" + group)
	})
	attachDialogueTool(t, rt, adapterConsumerOptions{session: func(_ context.Context, session, platform, actor string) bool {
		return platform == "fixture" && session == "session-"+actor
	}})
	var work sync.WaitGroup
	for i := range 6 {
		work.Go(func() {
			group := fmt.Sprintf("lane-%d", i)
			in := dialogueRequestFor(group)
			in.Actor.UserID, in.SessionID = group, "session-"+group
			out := client.Dialogue(ctx, in, nil)
			if out.Error != nil || out.Content != "answer-"+group || out.Usage.PromptTokens != 3 || out.Usage.CompletionTokens != 4 {
				t.Errorf("%s: %+v", group, out)
			}
		})
	}
	work.Wait()
	if calls.Load() != 12 {
		t.Fatalf("model calls=%d", calls.Load())
	}
}
