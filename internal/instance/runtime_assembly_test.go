package instance

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func TestRuntimeAssemblyDefinitionValidation(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "definition-validation").ID]
	var activated atomic.Bool
	leaf := pluginlife.Definition{ID: "leaf", Source: pluginlife.Native, Version: "1"}
	leaf.Activate = func(context.Context, *pluginlife.Run) error {
		activated.Store(true)
		return nil
	}
	dependency := func(id, requires string) pluginlife.Definition {
		return pluginlife.Definition{ID: id, Source: pluginlife.Native, Version: "1",
			Requires: []pluginlife.Key{{Plugin: requires, Name: "service"}}, Activate: leaf.Activate}
	}
	for _, tc := range []struct {
		name  string
		defs  []pluginlife.Definition
		want  string
		cause error
	}{
		{name: "duplicate", defs: []pluginlife.Definition{leaf, leaf}, want: "native plugin ID"},
		{name: "blank", defs: []pluginlife.Definition{{ID: " ", Source: pluginlife.Native}}, want: "native plugin ID"},
		{name: "reserved backup ID", defs: []pluginlife.Definition{{ID: artifacts.Sticker, Source: pluginlife.Native}}, want: "native plugin ID"},
		{name: "hidden business ID", defs: []pluginlife.Definition{{ID: balanceServiceName, Source: pluginlife.Native, Version: "1", Activate: leaf.Activate}}, want: "native plugin ID"},
		{name: "local shadow of hidden business ID", defs: []pluginlife.Definition{{ID: balanceServiceName, Source: pluginlife.Local, Version: "1", Activate: leaf.Activate}}, want: "native plugin ID"},
		{name: "nil activation", defs: []pluginlife.Definition{{ID: "missing-activate", Source: pluginlife.Native, Version: "1"}}, cause: pluginlife.ErrConflict},
		{name: "cycle", defs: []pluginlife.Definition{dependency("a", "b"), dependency("b", "a")}, cause: pluginlife.ErrCycle},
		{name: "self", defs: []pluginlife.Definition{dependency("a", "a")}, cause: pluginlife.ErrCycle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activated.Store(false)
			host := candidateHost(m, item, item.config, true)
			host.additionalPlugins = func() []pluginlife.Definition { return tc.defs }
			rt, err := buildRuntime(host, nil)
			if rt != nil || err == nil || tc.cause != nil && !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected runtime/error: %p %v", rt, err)
			}
			if activated.Load() {
				t.Fatal("invalid candidate activated a definition")
			}
		})
	}
}

func TestRuntimeAssemblyHostOnlyWaitsForService(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "host-only").ID]
	if err := item.runtime.assembly.lifecycle.Disable(balanceServiceName); err != nil {
		t.Fatal(err)
	}
	host := candidateHost(m, item, item.config, true)
	const id = "waiting-client"
	host.additionalPlugins = func() []pluginlife.Definition {
		return []pluginlife.Definition{{ID: id, Source: pluginlife.Native, Version: "1", RequiresServices: []string{"missing-fixture"}, Activate: func(context.Context, *pluginlife.Run) error {
			t.Error("consumer activated without its required service")
			return nil
		}}}
	}
	rt, err := buildRuntime(host, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	if rt.Engine != nil || rt.Onebot != nil || rt.startLegacy != nil || rt.Handler == nil {
		t.Fatal("host-only runtime did not construct just the host")
	}
	for _, name := range []string{pluginstorage.ServiceName, pluginresources.FilesServiceName, pluginresources.AssetsServiceName, pluginresources.CacheServiceName} {
		if status, ok := rt.assembly.lifecycle.ServiceStatus(name); !ok || status.Held || status.Generation == 0 {
			t.Fatalf("resource service %q unavailable: %+v", name, status)
		}
	}
	if status, ok := rt.assembly.lifecycle.Status(id); !ok || status.State != pluginlife.Waiting || !status.Enabled || status.Err != nil {
		t.Fatalf("required service should wait: %+v %t", status, ok)
	}
	if slices.Contains(rt.assembly.nativeIDs, balanceServiceName) || !slices.Contains(rt.assembly.protectedIDs, balanceServiceName) || !slices.Contains(rt.assembly.nativeIDs, id) {
		t.Fatalf("registered IDs %v, protected IDs %v", rt.assembly.nativeIDs, rt.assembly.protectedIDs)
	}
	if status, ok := rt.assembly.lifecycle.Status(balanceServiceName); ok {
		t.Fatalf("hidden business plugin was registered: %+v", status)
	}
	intents, err := loadNativePluginIntents(t.Context(), m.db, item.id, rt.assembly.protectedIDs)
	if err != nil || intents[balanceServiceName] {
		t.Fatalf("hidden business intent: %v, err %v", intents, err)
	}
}

func TestRuntimeAssemblyDependencyOrderAndConcurrentClose(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "close-order").ID]
	host := candidateHost(m, item, item.config, true)
	var order []string
	const service = "fixture-order"
	host.additionalPlugins = func() []pluginlife.Definition {
		return []pluginlife.Definition{
			{ID: "order-consumer", Source: pluginlife.Native, Version: "1", RequiresServices: []string{service}, Activate: func(ctx context.Context, r *pluginlife.Run) error {
				value, err := r.ServiceByName(service).CallOperation(ctx, "test", nil)
				if err != nil || value != "ready" {
					t.Errorf("provider was not ready: %v, %v", value, err)
				}
				order = append(order, "consumer")
				return r.Own(func() error { order = append(order, "-consumer"); return nil })
			}},
			{ID: "order-provider", Source: pluginlife.Native, Version: "1", ProvidesServices: []string{service}, Activate: func(_ context.Context, r *pluginlife.Run) error {
				order = append(order, "provider")
				if err := r.Own(func() error { order = append(order, "-provider"); return nil }); err != nil {
					return err
				}
				return r.ProvideService(service, map[string]pluginlife.Handler{"test": func(context.Context, any) (any, error) { return "ready", nil }})
			}},
		}
	}
	rt, err := buildRuntime(host, func(b *runtimeBuild) error {
		for _, name := range []string{"first", "last"} {
			b.onClose(name, func() {
				if b.Scope.Context().Err() == nil {
					t.Error("host cleanup preceded scope cancellation")
				}
				order = append(order, "-"+name)
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	for _, id := range []string{"order-provider", "order-consumer"} {
		if status, ok := rt.assembly.lifecycle.Status(id); !ok || status.State != pluginlife.Active {
			t.Fatalf("plugin %q did not activate: %+v", id, status)
		}
	}
	drained := make(chan struct{})
	rt.Scope.Go(func() { <-rt.Scope.Context().Done(); close(drained) })
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := rt.assembly.Close(); err != nil {
				t.Error(err)
			}
			select {
			case <-drained:
			default:
				t.Error("returned before scope drained")
			}
		})
	}
	wg.Wait()
	if want := []string{"provider", "consumer", "-consumer", "-provider", "-last", "-first"}; !slices.Equal(order, want) {
		t.Fatalf("activation and close order %v, want %v", order, want)
	}
}

func TestRuntimeAssemblyFailureRollsBackCandidate(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "rollback-candidate").ID]
	initFailure, closeFailure := errors.New("configure failed"), errors.New("release failed")
	for _, failure := range []string{"configure", "duplicate handler", "mux conflict", "nil handler", "typed nil handler", "duplicate tools", "nil tool", "typed nil tool", "typed nil child", "typed nil catalog", "nil closer"} {
		t.Run(failure, func(t *testing.T) {
			host := candidateHost(m, item, item.config, true)
			var candidate *runtimeBuild
			var order []string
			configure := func(b *runtimeBuild) error {
				candidate = b
				b.Engine = &llm.Engine{Scope: b.Scope}
				b.handle("/item/{name}", http.NotFoundHandler())
				b.tools = []llm.ToolExecutor{tools.StaySilentTool()}
				for _, name := range []string{"first", "second"} {
					b.onClose(name, func() { order = append(order, name) })
				}
				if failure == "configure" {
					b.onClose("panic", func() { panic("broken release") })
					b.assembly.own("last", func() error { order = append(order, "third"); return closeFailure })
					return initFailure
				}
				switch failure {
				case "duplicate handler":
					b.handle("/item/{name}", http.NotFoundHandler())
				case "mux conflict":
					b.handle("/item/{other}", http.NotFoundHandler())
				case "nil handler":
					b.handle("/nil", nil)
				case "typed nil handler":
					b.handle("/nil", (*http.ServeMux)(nil))
				case "duplicate tools":
					b.childTools = []llm.ToolExecutor{tools.StaySilentTool()}
				case "nil tool":
					b.tools = append(b.tools, nil)
				case "typed nil tool":
					b.tools = append(b.tools, (*tools.Tool)(nil))
				case "typed nil child":
					b.childTools = []llm.ToolExecutor{(*tools.Tool)(nil)}
				case "typed nil catalog":
					b.catalog = []llm.ToolExecutor{(*tools.Tool)(nil)}
				case "nil closer":
					b.onClose("bad-owner", nil)
				}
				b.onClose("third", func() { order = append(order, "third") })
				return nil
			}
			rt, err := buildRuntime(host, configure)
			if rt != nil || err == nil || candidate == nil {
				t.Fatalf("failed candidate escaped: %p %v", rt, err)
			}
			if candidate.Handler != nil || candidate.Engine.ToolRegistry != nil || candidate.Scope.Context().Err() == nil {
				t.Fatal("failed candidate published routes or tools, or kept its scope open")
			}
			closed := candidate.assembly.Close()
			switch failure {
			case "configure":
				if !errors.Is(err, initFailure) || !errors.Is(err, closeFailure) || !errors.Is(closed, closeFailure) ||
					!strings.Contains(err.Error(), "broken release") || !strings.Contains(err.Error(), "close runtime last") {
					t.Fatalf("construction or close error lost: %v, %v", err, closed)
				}
			case "duplicate tools":
				if !errors.Is(err, toolruntime.ErrConflict) {
					t.Fatal(err)
				}
			case "nil closer":
				if !strings.Contains(err.Error(), "bad-owner") {
					t.Fatal(err)
				}
			}
			if want := []string{"third", "second", "first"}; !slices.Equal(order, want) || failure != "configure" && closed != nil {
				t.Fatalf("rollback order %v, want %v (close error %v)", order, want, closed)
			}
		})
	}
}

func TestRuntimeAssemblyDeferredNativeWorkers(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "deferred-native").ID
	item := m.instances[id]
	key := pluginlife.Key{Plugin: "probe", Name: "ready"}
	build := func(t *testing.T, enabled, fail bool) (*Runtime, *atomic.Int32, *atomic.Int32, *pluginlife.Service, chan string) {
		t.Helper()
		var started, ticks atomic.Int32
		var consumer pluginlife.Service
		activationFailure := errors.New("fixture activation failure")
		changes := make(chan string, 4)
		host := candidateHost(m, item, item.config, enabled)
		host.additionalPlugins = func() []pluginlife.Definition {
			return []pluginlife.Definition{
				pluginlife.Definition{ID: "probe", Version: "1", Source: pluginlife.Native, Activate: func(ctx context.Context, r *pluginlife.Run) error {
					if err := r.Provide(key.Name, func(context.Context, any) (any, error) { return "ok", nil }); err != nil {
						return err
					}
					if err := r.Go(func(ctx context.Context) error {
						started.Add(1)
						<-ctx.Done()
						return nil
					}); err != nil {
						return err
					}
					if err := r.Every(time.Millisecond, func(context.Context) error { ticks.Add(1); return nil }); err != nil {
						return err
					}
					if fail {
						return activationFailure
					}
					return nil
				}},
				pluginlife.Definition{ID: "probe-consumer", Version: "1", Source: pluginlife.Native, Requires: []pluginlife.Key{key}, Activate: func(_ context.Context, r *pluginlife.Run) error {
					consumer = r.Service(key)
					return nil
				}},
				pluginlife.Definition{ID: "probe-observer", Version: "1", Source: pluginlife.Native, Optional: []pluginlife.Key{key},
					Changed:  func(_ *pluginlife.Run, _ pluginlife.Key, _ pluginlife.Service) { changes <- "changed" },
					Activate: func(context.Context, *pluginlife.Run) error { return nil }},
			}
		}
		rt, err := buildRuntime(host, configureLegacy)
		if fail {
			if !errors.Is(err, activationFailure) || rt != nil {
				t.Fatalf("failing native activation was accepted: %p %v", rt, err)
			}
			return nil, &started, &ticks, &consumer, changes
		}
		if err != nil {
			t.Fatal(err)
		}
		return rt, &started, &ticks, &consumer, changes
	}
	noEarly := func(t *testing.T, started, ticks *atomic.Int32, changes <-chan string) {
		t.Helper()
		for range 32 {
			runtime.Gosched()
		}
		if started.Load() != 0 || ticks.Load() != 0 {
			t.Fatalf("native workers ran before publication: started=%d ticks=%d", started.Load(), ticks.Load())
		}
		select {
		case event := <-changes:
			t.Fatalf("optional observer ran before publication: %s", event)
		default:
		}
	}
	t.Run("disabled-passive", func(t *testing.T) {
		rt, started, ticks, consumer, changes := build(t, false, false)
		defer rt.Stop()
		noEarly(t, started, ticks, changes)
		if rt.Scope.Context().Err() == nil {
			t.Fatal("disabled management runtime active")
		}
		if status, ok := rt.assembly.lifecycle.Status("probe"); !ok || status.State != pluginlife.Active || !status.Enabled {
			t.Fatalf("disabled passive provider status: %+v %t", status, ok)
		}
		if value, err := consumer.Call(t.Context(), nil); err != nil || value != "ok" {
			t.Fatalf("disabled passive service: %v %v", value, err)
		}
		if rt.Engine.ToolRegistry[balancequery.ToolName] == nil {
			t.Fatal("disabled management runtime lost the direct balance query tool")
		}
		rt.StartBackground()
		noEarly(t, started, ticks, changes)
	})
	t.Run("enabled-unpublished", func(t *testing.T) {
		rt, started, ticks, consumer, changes := build(t, true, false)
		defer rt.Stop()
		noEarly(t, started, ticks, changes)
		if value, err := consumer.Call(t.Context(), nil); err != nil || value != "ok" {
			t.Fatalf("unpublished passive service: %v %v", value, err)
		}
		rt.StartBackground()
		deadline := time.Now().Add(3 * time.Second)
		for started.Load() == 0 || ticks.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("worker or timer was not admitted after publication")
			}
			runtime.Gosched()
		}
		select {
		case event := <-changes:
			if event != "changed" {
				t.Fatalf("optional event %q", event)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("optional observer did not start after publication")
		}
		rt.StartBackground()
		rt.assembly.lifecycle.Start()
		for range 32 {
			runtime.Gosched()
		}
		if started.Load() != 1 {
			t.Fatalf("worker admitted %d times", started.Load())
		}
	})
	t.Run("failed-candidate", func(t *testing.T) {
		_, started, ticks, _, changes := build(t, true, true)
		noEarly(t, started, ticks, changes)
	})
}

type rollbackTestTool struct {
	name string
}

func (t rollbackTestTool) Name() string                   { return t.name }
func (t rollbackTestTool) Description() string            { return "fixture" }
func (t rollbackTestTool) Parameters() map[string]any     { return map[string]any{"type": "object"} }
func (t rollbackTestTool) Execute(string) (string, error) { return t.name, nil }
func (t rollbackTestTool) ExecuteContext(context.Context, string) (string, error) {
	return t.name, nil
}

func TestRuntimeAssemblyToolRollbackRestoresEngine(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "rollback-tools").ID]
	for _, failure := range []string{"duplicate catalog", "native activation", "fresh engine"} {
		t.Run(failure, func(t *testing.T) {
			host := candidateHost(m, item, item.config, true)
			var order []string
			activationFailure := errors.New("fixture activation failure")
			disposalFailure := errors.New("fixture plugin disposal failure")
			if failure == "native activation" {
				host.additionalPlugins = func() []pluginlife.Definition {
					return []pluginlife.Definition{{ID: "failing", Version: "1", Source: pluginlife.Native, Activate: func(_ context.Context, r *pluginlife.Run) error {
						if err := r.Own(func() error { order = append(order, "first"); return nil }); err != nil {
							return err
						}
						if err := r.Own(func() error { panic("broken plugin release") }); err != nil {
							return err
						}
						if err := r.Own(func() error { order = append(order, "last"); return disposalFailure }); err != nil {
							return err
						}
						return activationFailure
					}}}
				}
			}
			var engine *llm.Engine
			oldTool := rollbackTestTool{"prior"}
			rt, err := buildRuntime(host, func(b *runtimeBuild) error {
				engine = &llm.Engine{Scope: b.Scope}
				b.Engine = engine
				if failure != "fresh engine" {
					if err := engine.InstallTools([]llm.ToolExecutor{oldTool}, nil); err != nil {
						return err
					}
				}
				b.tools = []llm.ToolExecutor{rollbackTestTool{"candidate"}}
				b.childTools = []llm.ToolExecutor{rollbackTestTool{"child"}}
				if failure != "native activation" {
					b.catalog = []llm.ToolExecutor{rollbackTestTool{"candidate"}}
				}
				return nil
			})
			if rt != nil || err == nil || engine == nil || engine.Scope.Context().Err() == nil {
				t.Fatalf("unexpected construction result: %p %v", rt, err)
			}
			if failure == "native activation" {
				if !errors.Is(err, activationFailure) || !errors.Is(err, disposalFailure) || !strings.Contains(err.Error(), "broken plugin release") || !slices.Equal(order, []string{"last", "first"}) {
					t.Fatalf("native candidate rollback: %v, %v", err, order)
				}
			} else if !strings.Contains(err.Error(), "duplicate native tool") {
				t.Fatal(err)
			}
			if failure == "fresh engine" {
				if engine.ToolRegistry != nil || engine.SubagentTools != nil || len(engine.ModelTools()) != 0 {
					t.Fatalf("fresh engine retained staged tools: %+v / %+v", engine.ToolRegistry, engine.SubagentTools)
				}
				return
			}
			if len(engine.ToolRegistry) != 1 || engine.ToolRegistry[oldTool.Name()] != oldTool || engine.SubagentTools == nil || len(engine.SubagentTools) != 0 {
				t.Fatalf("prior registries not restored: %+v / %+v", engine.ToolRegistry, engine.SubagentTools)
			}
			if list := engine.ModelTools(); len(list) != 1 || list[0].Name != oldTool.Name() {
				t.Fatalf("actual tool catalog was not restored: %+v", list)
			}
			if value, err := engine.ToolRegistry[oldTool.Name()].Execute("{}"); err != nil || value != oldTool.Name() {
				t.Fatalf("prior tool invocation: %v %v", value, err)
			}
		})
	}
}
