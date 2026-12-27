package instance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

type runtimeEventFixture struct {
	hub *events.Hub
	got chan uint64
}

func receiveEvent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runtime event")
		var zero T
		return zero
	}
}

func TestRuntimeModuleEventHubLifecycleAndInstanceIsolation(t *testing.T) {
	m := testManager(t)
	fixtures := make(map[string]*runtimeEventFixture)
	var mu sync.Mutex
	build := m.buildRuntime
	m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		fixture := &runtimeEventFixture{got: make(chan uint64, 8)}
		modules := append(builtinRuntimeModules(), RuntimeModule{
			Name: "fixture-events", Dependencies: []string{"agent"},
			Init: func(d RuntimeDependencies) (RuntimeContribution, error) {
				fixture.hub = d.eventHub
				if d.eventHub == nil {
					return RuntimeContribution{}, errors.New("missing runtime event hub")
				}
				return RuntimeContribution{}, nil
			},
		})
		host := candidateHost(manager, item, config, enabled)
		host.additionalPlugins = func() []pluginlife.Definition {
			return []pluginlife.Definition{{
				ID: "fixture-event-listener", Version: "1", Source: pluginlife.Native,
				Activate: func(_ context.Context, r *pluginlife.Run) error {
					if !enabled {
						return nil
					}
					generation := r.Generation
					_, err := fixture.hub.SubscribeRun(r, "fixture/event", func(ctx context.Context, call *events.Call) (any, error) {
						if runtimescope.FromContext(ctx) != nil {
							return nil, errors.New("event listener inherited host scope")
						}
						fixture.got <- generation
						return generation, nil
					}, false)
					return err
				},
			}}
		}
		runtime, err := buildRuntimeWithModules(host, modules)
		if err != nil {
			return nil, err
		}
		if enabled {
			mu.Lock()
			fixtures[item.id] = fixture
			mu.Unlock()
		}
		return runtime, nil
	}
	defer func() { m.buildRuntime = build }()

	first := create(t, m, "event-first")
	second := create(t, m, "event-second")
	if err := m.Enable(first.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(second.ID, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	fa, fb := fixtures[first.ID], fixtures[second.ID]
	mu.Unlock()
	if fa == nil || fb == nil || fa.hub == nil || fb.hub == nil || fa.hub == fb.hub {
		t.Fatalf("runtime event hubs not isolated: first=%+v second=%+v", fa, fb)
	}
	value, err := fa.hub.Serial(context.Background(), "fixture/event", "payload")
	if err != nil {
		t.Fatal(err)
	}
	generation, ok := value.(uint64)
	if !ok || generation == 0 {
		t.Fatalf("first runtime event value = %v", value)
	}
	if got := receiveEvent(t, fa.got); got != generation {
		t.Fatalf("first listener generation = %d, want %d", got, generation)
	}
	select {
	case got := <-fb.got:
		t.Fatalf("first instance dispatch reached second instance: %d", got)
	default:
	}
	value, err = fb.hub.Bail(context.Background(), "fixture/event", "payload")
	if err != nil {
		t.Fatalf("second runtime event = %v, %v", value, err)
	}
	secondGeneration, ok := value.(uint64)
	if !ok || secondGeneration == 0 {
		t.Fatalf("second runtime event value = %v", value)
	}
	if got := receiveEvent(t, fb.got); got != secondGeneration {
		t.Fatalf("second listener generation = %d, want %d", got, secondGeneration)
	}

	if err := m.Enable(first.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := fa.hub.Subscribe("host", "after-close", func(context.Context, *events.Call) (any, error) {
		return nil, nil
	}, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription after runtime stop = %v", err)
	}
	if value, err := fa.hub.Waterfall(context.Background(), "fixture/event", "payload"); err != nil || value != nil {
		t.Fatalf("dispatch after runtime stop = %v, %v", value, err)
	}
	if value, err := fb.hub.Serial(context.Background(), "fixture/event", "payload"); err != nil || value != secondGeneration {
		t.Fatalf("independent runtime after first stop = %v, %v", value, err)
	}
	if got := receiveEvent(t, fb.got); got != secondGeneration {
		t.Fatalf("second listener after first stop = %d, want %d", got, secondGeneration)
	}

	var failedHub *events.Hub
	injected := errors.New("fixture event module failure")
	failedModules := append(builtinRuntimeModules(), RuntimeModule{
		Name: "fixture-event-failure", Dependencies: []string{"agent"},
		Init: func(d RuntimeDependencies) (RuntimeContribution, error) {
			failedHub = d.eventHub
			if failedHub == nil {
				return RuntimeContribution{}, errors.New("missing runtime event hub")
			}
			return RuntimeContribution{}, injected
		},
	})
	item := m.instances[second.ID]
	item.mu.RLock()
	config := item.config
	item.mu.RUnlock()
	failedRuntime, err := buildRuntimeWithModules(candidateHost(m, item, config, true), failedModules)
	if failedRuntime != nil || !errors.Is(err, injected) || failedHub == nil {
		t.Fatalf("failed candidate runtime=%p err=%v hub=%p", failedRuntime, err, failedHub)
	}
	if _, err := failedHub.Subscribe("host", "failed-runtime", func(context.Context, *events.Call) (any, error) {
		return nil, nil
	}, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("failed candidate event hub was not closed: %v", err)
	}
}
