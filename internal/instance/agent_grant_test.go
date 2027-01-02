//go:build plugins

package instance

import (
	"context"
	"errors"
	"strings"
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

// Use the real staged extension grant, but keep the dialogue handler in Go.
// The scheduled fixture neither declares dialogue nor receives any user data.
func TestPluginDialogueGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(*runtimeBuild) error { return nil })
	id := create(t, m, "grant").ID
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Enable(id, true))
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	var requests atomic.Int32
	started := make(chan struct{})
	must(graph.Register(ctx, pluginlife.Definition{ID: "task-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) {
				return &taskModel{chat: func(call context.Context, req core.ChatRequest) *core.ChatResponse {
					if requests.Add(1) == 1 {
						close(started)
						<-call.Done()
						return taskAnswer("late")
					}
					return taskAnswer(strings.Repeat("b", 2500))
				}}, nil
			})
		},
	}, true))
	cfg := agentFixture(t, rt, func(context.Context, pluginpoc.CapabilityRequest) (string, error) {
		t.Error("unexpected guest capability call")
		return "false", nil
	})
	def, err := rt.assembly.controlledDefinition(pluginpoc.ExtensionConfig{
		Identity: cfg.Identity, Script: cfg.Script, Spec: cfg.Spec, Gate: cfg.Gate, GrantedCapabilities: cfg.GrantedCapabilities,
		BindService: func(_ context.Context, run *pluginlife.Run, ext *pluginpoc.Extension, _ pluginpoc.ExtensionServiceSpec) (bool, error) {
			if !ext.BoundTo(run) || ext.Identity().Instance != id {
				return true, pluginpoc.ErrDenied
			}
			models := modelservice.ForRun(run)
			handle := func(call context.Context, turn agentservice.DialogueTurn) agentservice.Delivery {
				snapshot, target, err := models.ResolveForTurn(call, modelservice.WorkloadDialogue, turn.Scope)
				if err != nil {
					return agentservice.Delivery{Error: err}
				}
				var settlement modelservice.Settlement
				resp, err := models.Dialogue(0).Chat(settlement.WithContext(models.WithSnapshot(call, snapshot)), core.ChatRequest{
					Model: target.UpstreamModel, UsageModule: "dialogue", BoundedOutput: true, MaxTokens: 2048,
					Messages: []core.ChatMessage{{Role: core.RoleUser, Content: turn.Text}},
				})
				usage, _ := settlement.Completed(resp, err)
				if err != nil {
					return agentservice.Delivery{Usage: usage, Error: err}
				}
				text, blocked := turn.ReviewReply(call, resp.Message.Content.(string))
				return agentservice.Delivery{Content: text, OutputBlocked: blocked, Usage: usage}
			}
			model := run.ServiceByName(modelservice.Name)
			valid := func() bool { return ext.Valid() && model.Available() }
			return true, agentservice.ProvideGuardedDialogue(run, id, rt.security, rt.Scope.Log(), handle, nil, valid, ext.GrantDone())
		},
	})
	must(err)
	must(graph.Register(ctx, def, true))
	var client agentservice.Client
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true))
	grant := pluginpoc.CapabilityIdentity(cfg.Identity)
	grant.Generation = adapterWaitState(t, graph, def.ID, pluginlife.Active).Generation
	in := agentservice.DialogueInput{SessionID: "fixture", Actor: security.Principal{Platform: "fixture", UserID: "actor"}, Text: "question"}
	for _, phase := range []string{"model", "stream"} {
		result := make(chan agentservice.Delivery, 1)
		chunk := make(chan struct{})
		var chunks atomic.Int32
		go func() {
			result <- client.Dialogue(ctx, in, func(call context.Context, _ string) error {
				if chunks.Add(1) == 1 {
					close(chunk)
				}
				<-call.Done()
				return nil
			})
		}()
		wait, want := started, int32(0)
		if phase == "stream" {
			wait, want = chunk, 1
		}
		select {
		case <-wait:
		case out := <-result:
			t.Fatalf("%s ended early: %+v", phase, out)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if !cfg.Gate.Revoke(grant) {
			t.Fatal("missing active grant")
		}
		select {
		case out := <-result:
			if out.Content != "" || out.Error == nil || !out.Silent || out.Usage.PromptTokens != 3 || out.Usage.CompletionTokens != 4 || chunks.Load() != want {
				t.Fatalf("%s: %+v chunks=%d", phase, out, chunks.Load())
			}
		case <-ctx.Done():
			t.Fatal("revocation did not reach " + phase)
		}
		if out := client.Dialogue(ctx, in, nil); !errors.Is(out.Error, pluginlife.ErrRetired) || out.Content != "" {
			t.Fatal("revoked call admitted")
		}
		if state, _ := graph.Status(def.ID); state.State != pluginlife.Active || state.Generation != grant.Generation {
			t.Fatal("provider itself retired")
		}
		must(graph.Disable(def.ID))
		must(graph.Enable(ctx, def.ID))
		adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
		next := adapterWaitState(t, graph, def.ID, pluginlife.Active).Generation
		if next == grant.Generation || cfg.Gate.Revoke(grant) {
			t.Fatal("old grant crossed activation")
		}
		grant.Generation = next
	}
	if out := client.Dialogue(ctx, in, nil); out.Error != nil || out.Content != strings.Repeat("b", 2500) || requests.Load() != 3 || rt.Engine != nil {
		t.Fatalf("recovery: error=%v bytes=%d requests=%d", out.Error, len(out.Content), requests.Load())
	}
}
