package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestRuntimeModuleObservationGenerations(t *testing.T) {
	m := testManager(t)
	a := create(t, m, "observer-a").ID
	b := create(t, m, "observer-b").ID
	type listener struct {
		feed observation.Feed
		got  chan observation.Event
	}
	var current *listener
	injected := errors.New("failure after staged subscription")
	build := func(item *managed, config *instanceconfig.Store, enabled, fail bool) (*Runtime, error) {
		l := &listener{got: make(chan observation.Event, 8)}
		current = l
		modules := append(builtinRuntimeModules(), RuntimeModule{Name: "fixture-observer", Dependencies: []string{"agent"}, Init: func(d RuntimeDependencies) (RuntimeContribution, error) {
			l.feed = d.events
			_, err := d.events.Subscribe(func(ctx context.Context, ev observation.Event) error {
				if runtimescope.FromContext(ctx) != nil {
					t.Error("observer sees host scope")
				}
				select {
				case l.got <- ev:
				case <-ctx.Done():
				}
				return nil
			})
			if !enabled && errors.Is(err, context.Canceled) {
				return RuntimeContribution{}, nil
			}
			if err != nil {
				return RuntimeContribution{}, err
			}
			if !enabled {
				t.Error("disabled runtime admitted observer")
			}
			if fail {
				return RuntimeContribution{}, injected
			}
			return RuntimeContribution{}, nil
		}})
		r, err := buildRuntimeWithModules(candidateHost(m, item, config, enabled), modules)
		if err != nil {
			return nil, err
		}
		idle := make(chan struct{})
		go func() { r.Scope.Wait(); close(idle) }()
		select {
		case <-idle:
		case <-time.After(2 * time.Second):
			r.Stop()
			t.Fatal("started observer before publication")
		}
		r.Engine.ModelRouter = nil
		r.Engine.Provider = &stepSecurityLLMProvider{onCall: func(int, core.ChatRequest) (*core.ChatResponse, error) {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "fixture-answer"}}, nil
		}}
		return r, nil
	}
	m.buildRuntime = func(_ *Manager, i *managed, c *instanceconfig.Store, enabled bool) (*Runtime, error) {
		return build(i, c, enabled, false)
	}
	enable := func(id string, enabled bool) *listener {
		t.Helper()
		if err := m.Enable(id, enabled); err != nil {
			t.Fatal(err)
		}
		return current
	}
	rejected := func(l *listener) {
		t.Helper()
		if _, err := l.feed.Subscribe(func(context.Context, observation.Event) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("stale feed: %v", err)
		}
	}
	run := func(id string, l *listener) string {
		t.Helper()
		result := m.instances[id].runtime.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "private-prompt"}}, llm.RunContext{
			ActorPlatform: "fixture", ActorUserID: "fixture-actor", InstanceID: id,
		})
		if result.Content != "fixture-answer" || result.Error != nil {
			t.Fatalf("unexpected response %+v", result)
		}
		var request string
		for _, kind := range []observation.Kind{observation.RunStarted, observation.RunCompleted} {
			select {
			case ev := <-l.got:
				if ev.InstanceID != id || ev.Type != kind || ev.RequestID == "" || (request != "" && ev.RequestID != request) {
					t.Fatalf("wrong runtime event: %+v", ev)
				}
				request = ev.RequestID
			case <-time.After(3 * time.Second):
				t.Fatalf("missing %s", kind)
			}
		}
		return request
	}
	first := enable(a, true)
	other := enable(b, true)
	old := m.instances[a].runtime
	firstID := run(a, first)
	if candidate, err := build(m.instances[a], m.instances[a].config, true, true); candidate != nil || !errors.Is(err, injected) {
		t.Fatalf("rollback candidate=%p err=%v", candidate, err)
	}
	rejected(current)
	run(b, other)
	run(a, first)
	// A previously admitted operation can return after a rebuild. Its
	// publisher must remain bound to the canceled generation.
	late := old.assembly.events.Publisher().StartRun()
	select {
	case ev := <-first.got:
		if ev.Type != observation.RunStarted {
			t.Fatalf("unexpected old event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old generation never started")
	}
	disabled := enable(a, false)
	rejected(disabled)
	rejected(first)
	next := enable(a, true)
	late.Sent()
	late.Complete(false)
	old.Stop()
	if run(a, next) == firstID || len(first.got) != 0 || len(disabled.got) != 0 {
		t.Fatal("event crossed generations")
	}
	run(b, other)
}
