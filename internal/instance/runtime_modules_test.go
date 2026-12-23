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
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func moduleFixture() RuntimeDependencies {
	return RuntimeDependencies{scope: runtimescope.New(nil, nil, logs.New("fixture", "runtime", 16))}
}

func TestRuntimeModulePreflight(t *testing.T) {
	called := false
	init := func(RuntimeDependencies) (RuntimeContribution, error) {
		called = true
		return RuntimeContribution{}, nil
	}
	leaf := RuntimeModule{Name: "leaf", Init: init}
	for name, bad := range map[string][]RuntimeModule{
		"duplicate": {leaf},
		"missing":   {{"a", []string{"absent"}, init}},
		"cycle":     {{"a", []string{"b"}, init}, {"b", []string{"a"}, init}},
		"self":      {{"a", []string{"a"}, init}},
		"blank":     {{" ", nil, init}},
		"nil":       {{Name: "a"}},
	} {
		t.Run(name, func(t *testing.T) {
			var a runtimeAssembly
			d := moduleFixture()
			if err := a.init(d, append([]RuntimeModule{leaf}, bad...)); err == nil || called || d.scope.Context().Err() == nil {
				t.Fatalf("preflight: err=%v called=%t canceled=%v", err, called, d.scope.Context().Err())
			}
		})
	}
}

func TestRuntimeModuleOrderAndConcurrentClose(t *testing.T) {
	var a runtimeAssembly
	d := moduleFixture()
	var events []string
	module := func(name string, requires ...string) RuntimeModule {
		return RuntimeModule{name, requires, func(deps RuntimeDependencies) (RuntimeContribution, error) {
			var c RuntimeContribution
			if a.modules[len(events)].state != moduleInitializing {
				t.Fatalf("initializing %s: %v", name, a.modules)
			}
			events = append(events, name)
			if name == "base" {
				c.services.engine = &llm.Engine{Scope: d.scope}
			} else if deps.engine == nil {
				t.Fatal("missing previously constructed engine")
			}
			c.onClose(func() {
				if d.scope.Context().Err() == nil {
					t.Error("cleanup preceded cancellation")
				}
				events = append(events, "-"+name)
			})
			return c, nil
		}}
	}
	if err := a.init(d, []RuntimeModule{module("app", "b", "a"), module("a", "base"), module("base"), module("b", "base")}); err != nil {
		t.Fatal(err)
	}
	for _, m := range a.modules {
		if m.state != moduleActive {
			t.Fatalf("not active: %v", m)
		}
	}
	drained := make(chan struct{})
	d.scope.Go(func() { <-d.scope.Context().Done(); close(drained) })
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := a.Close(); err != nil {
				t.Error(err)
			}
			select {
			case <-drained:
			default:
				t.Error("returned before drain")
			}
		})
	}
	wg.Wait()
	if !slices.Equal(events, []string{"base", "b", "a", "app", "-app", "-a", "-b", "-base"}) {
		t.Fatal(events)
	}
	for _, m := range a.modules {
		if m.state != moduleStopped {
			t.Fatalf("not stopped: %v", m)
		}
	}
}

func TestRuntimeModuleRollbackIncludesFailingOwner(t *testing.T) {
	initFailure, closeFailure := errors.New("injected"), errors.New("release")
	for _, failure := range []string{"init", "service", "handler", "conflict", "tool", "nil tool", "nil handler"} {
		t.Run(failure, func(t *testing.T) {
			d := moduleFixture()
			engine := &llm.Engine{Scope: d.scope}
			var a runtimeAssembly
			var released []string
			first := RuntimeModule{Name: "first", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
				var c RuntimeContribution
				c.services.engine = engine
				c.handle("/item/{name}", http.NotFoundHandler())
				c.tools = []llm.ToolExecutor{tools.StaySilentTool()}
				c.onClose(func() { released = append(released, "first") })
				return c, nil
			}}
			last := RuntimeModule{Name: "last", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
				var c RuntimeContribution
				c.onClose(func() { released = append(released, "second") })
				c.onClose(func() { panic("broken release") })
				c.closers = append(c.closers, func() error { released = append(released, "third"); return closeFailure })
				switch failure {
				case "init":
					return c, initFailure
				case "service":
					c.services.engine = &llm.Engine{}
				case "handler":
					c.handle("/item/{name}", http.NotFoundHandler())
				case "conflict":
					c.handle("/item/{other}", http.NotFoundHandler())
				case "tool":
					c.childTools = []llm.ToolExecutor{tools.StaySilentTool()}
				case "nil tool":
					c.tools = []llm.ToolExecutor{nil}
				case "nil handler":
					c.handle("/nil", nil)
				}
				return c, nil
			}}
			err := a.init(d, []RuntimeModule{first, last})
			if err == nil || failure == "init" && !errors.Is(err, initFailure) || failure == "tool" && !errors.Is(err, toolruntime.ErrConflict) {
				t.Fatalf("construction error: %v", err)
			}
			if a.mux != nil || a.services.engine != nil || engine.ToolRegistry != nil || d.scope.Context().Err() == nil {
				t.Fatal("failed candidate applied registrations or kept scope open")
			}
			if err := a.Close(); !errors.Is(err, closeFailure) || !strings.Contains(err.Error(), "broken release") || !strings.Contains(err.Error(), "last") {
				t.Fatalf("lost cleanup error/owner: %v", err)
			}
			if !slices.Equal(released, []string{"third", "second", "first"}) || a.modules[0].state != moduleStopped || a.modules[1].state != moduleFailed {
				t.Fatalf("release=%v modules=%v", released, a.modules)
			}
		})
	}
}

func TestRuntimeModuleDeferredNativeWorkers(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "deferred-native").ID
	item := m.instances[id]
	key := pluginlife.Key{Plugin: "probe", Name: "ready"}
	build := func(enabled, fail bool) (*Runtime, *atomic.Int32, *atomic.Int32, *pluginlife.Service, chan string) {
		t.Helper()
		var started, ticks atomic.Int32
		var consumer pluginlife.Service
		changes := make(chan string, 4)
		modules := builtinRuntimeModules()
		last := &modules[len(modules)-1]
		base := last.Init
		last.Init = func(d RuntimeDependencies) (RuntimeContribution, error) {
			c, err := base(d)
			if err != nil {
				return c, err
			}
			c.plugins = append(c.plugins,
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
						return errors.New("fixture activation failure")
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
			)
			return c, nil
		}
		rt, err := buildRuntimeWithModules(candidateHost(m, item, item.config, enabled), modules)
		if fail {
			if err == nil || rt != nil {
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
		rt, started, ticks, consumer, changes := build(false, false)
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
		rt, started, ticks, consumer, changes := build(true, false)
		defer rt.Stop()
		noEarly(t, started, ticks, changes)
		if value, err := consumer.Call(t.Context(), nil); err != nil || value != "ok" {
			t.Fatalf("unpublished passive service: %v %v", value, err)
		}
		rt.StartBackground()
		deadline := time.Now().Add(3 * time.Second)
		for started.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("worker was not admitted after publication")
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
		_, started, ticks, _, changes := build(true, true)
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

func TestRuntimeModuleToolRollbackRestoresEngine(t *testing.T) {
	for _, failure := range []string{"duplicate catalog", "native activation"} {
		t.Run(failure, func(t *testing.T) {
			d := moduleFixture()
			engine := &llm.Engine{Scope: d.scope}
			oldTool := rollbackTestTool{"prior"}
			if err := engine.InstallTools([]llm.ToolExecutor{oldTool}, nil); err != nil {
				t.Fatal(err)
			}
			oldMain, oldChild := engine.ToolRegistry, engine.SubagentTools
			var a runtimeAssembly
			module := RuntimeModule{Name: "app", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
				var c RuntimeContribution
				c.services.engine = engine
				c.tools = []llm.ToolExecutor{rollbackTestTool{"candidate"}, rollbackTestTool{"child"}}
				if failure == "duplicate catalog" {
					c.tools = []llm.ToolExecutor{rollbackTestTool{"duplicate"}}
					c.catalog = []llm.ToolExecutor{rollbackTestTool{"duplicate"}}
				} else {
					c.plugins = []pluginlife.Definition{{ID: "failing", Version: "1", Source: pluginlife.Native, Activate: func(context.Context, *pluginlife.Run) error {
						return errors.New("fixture activation failure")
					}}}
				}
				return c, nil
			}}
			err := a.init(d, []RuntimeModule{module})
			if err == nil || failure == "duplicate catalog" && !strings.Contains(err.Error(), "duplicate native tool") || failure == "native activation" && !strings.Contains(err.Error(), "native plugin failing") {
				t.Fatalf("unexpected construction result: %v", err)
			}
			if engine.ToolRegistry == nil || engine.ToolRegistry["prior"] == nil || len(engine.ToolRegistry) != 1 {
				t.Fatalf("prior main tools not preserved: %+v", engine.ToolRegistry)
			}
			if engine.SubagentTools == nil || len(engine.SubagentTools) != 0 || engine.ToolRegistry["candidate"] != nil || engine.ToolRegistry["duplicate"] != nil {
				t.Fatalf("failed install leaked engine maps: %+v / %+v", engine.ToolRegistry, engine.SubagentTools)
			}
			if len(oldMain) != 1 || oldMain["prior"] == nil || oldChild == nil && engine.SubagentTools != nil {
				t.Fatal("original registrations were replaced")
			}
			toolsList := engine.ModelTools()
			if len(toolsList) != 1 || toolsList[0].Name != "prior" {
				t.Fatalf("actual invocation catalog leaked candidate tools: %+v", toolsList)
			}
			if value, err := engine.ToolRegistry["prior"].Execute("{}"); err != nil || value != "prior" {
				t.Fatalf("prior tool invocation damaged: %v %v", value, err)
			}
			if err := d.scope.Context().Err(); err == nil {
				t.Fatal("failed assembly left its scope open")
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("fresh-engine-child-rollback", func(t *testing.T) {
		d := moduleFixture()
		engine := &llm.Engine{Scope: d.scope}
		var a runtimeAssembly
		module := RuntimeModule{Name: "app", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
			var c RuntimeContribution
			c.services.engine = engine
			c.tools = []llm.ToolExecutor{rollbackTestTool{"main"}}
			c.childTools = []llm.ToolExecutor{rollbackTestTool{"child"}}
			c.catalog = []llm.ToolExecutor{rollbackTestTool{"main"}}
			return c, nil
		}}
		if err := a.init(d, []RuntimeModule{module}); err == nil {
			t.Fatal("duplicate catalog accepted")
		}
		if engine.ToolRegistry != nil || engine.SubagentTools != nil || len(engine.ModelTools()) != 0 {
			t.Fatalf("fresh engine retained failed registrations: %+v %+v", engine.ToolRegistry, engine.SubagentTools)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRuntimeModuleFailureWithCleanRollback(t *testing.T) {
	for _, failure := range []string{"init", "typed nil tool", "typed nil child", "typed nil handler", "nil closer"} {
		t.Run(failure, func(t *testing.T) {
			var a runtimeAssembly
			d := moduleFixture()
			var released []int
			engine := &llm.Engine{Scope: d.scope}
			first := RuntimeModule{Name: "first", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
				var c RuntimeContribution
				c.services.engine = engine
				c.onClose(func() { released = append(released, 1) })
				return c, nil
			}}
			last := RuntimeModule{Name: "last", Init: func(RuntimeDependencies) (RuntimeContribution, error) {
				var c RuntimeContribution
				c.onClose(func() { released = append(released, 2) })
				var err error
				switch failure {
				case "init":
					err = errors.New("injected init error")
				case "typed nil tool":
					c.tools = []llm.ToolExecutor{(*tools.Tool)(nil)}
				case "typed nil child":
					c.childTools = []llm.ToolExecutor{(*tools.Tool)(nil)}
				case "typed nil handler":
					c.handle("/invalid", (*http.ServeMux)(nil))
				case "nil closer":
					c.onClose(nil)
				}
				c.onClose(func() { released = append(released, 3) })
				return c, err
			}}
			if err := a.init(d, []RuntimeModule{first, last}); err == nil || !strings.Contains(err.Error(), "last") {
				t.Fatalf("expected module rejection: %v", err)
			}
			if a.mux != nil || engine.ToolRegistry != nil || a.modules[1].state != moduleFailed || d.scope.Context().Err() == nil {
				t.Fatalf("unexpected failed generation: %v", a.modules)
			}
			if err := a.Close(); err != nil || !slices.Equal(released, []int{3, 2, 1}) {
				t.Fatalf("rollback: err=%v released=%v", err, released)
			}
		})
	}
}
