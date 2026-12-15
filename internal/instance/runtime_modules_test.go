package instance

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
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
