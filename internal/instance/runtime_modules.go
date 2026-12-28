package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storageusage"
)

// RuntimeModule describes a built-in constructor, not a dynamic extension point.
// Init is synchronous. It must return all acquired closers even on error and
// leave activation (including worker admission) to the publishing Manager.
type RuntimeModule struct {
	Name         string
	Dependencies []string
	Init         func(RuntimeDependencies) (RuntimeContribution, error)
}

// RuntimeDependencies is passed by value. Scope includes the instance settings,
// logger and cancellation context; a disabled management scope starts canceled.
type RuntimeDependencies struct {
	runtimeHost
	scope      *runtimescope.Scope
	connection wsclient.Config
	stopping   *atomic.Bool
	events     observation.Feed
	eventHub   *events.Hub
	runtimeServices
}

type runtimeServices struct {
	models     *runtimeModels
	memory     *runtimeMemory
	features   *runtimeFeatures
	actions    *actionscat.Client
	skills     *skills.Module
	awareness  *proactive.AwarenessModule
	stickers   *runtimeStickers
	engine     *llm.Engine
	dispatcher *core.DefaultDispatcher
	platform   *runtimePlatform
	usage      *storageusage.Collector
}

type RuntimeContribution struct {
	catalog    []llm.ToolExecutor
	services   runtimeServices
	tools      []llm.ToolExecutor
	childTools []llm.ToolExecutor
	handlers   []runtimeHandler
	closers    []func() error
}

type runtimeHandler struct {
	pattern string
	handler http.Handler
}

func (c *RuntimeContribution) handle(pattern string, handler http.Handler) {
	c.handlers = append(c.handlers, runtimeHandler{pattern, handler})
}

func (c *RuntimeContribution) onClose(close func()) {
	if close == nil {
		c.closers = append(c.closers, nil)
		return
	}
	c.closers = append(c.closers, func() error { close(); return nil })
}

type moduleState uint8

const (
	moduleNew moduleState = iota
	moduleInitializing
	moduleActive // constructed and validated, not necessarily published
	moduleStopping
	moduleStopped
	moduleFailed
)

type moduleInstance struct {
	name    string
	state   moduleState
	closers []func() error
}

var pluginGeneration atomic.Uint64

// A generation owns its private registrations and its cleanup stack. There is
// one writer during construction; after handoff only Close changes module state.
type runtimeAssembly struct {
	lifecycle *pluginlife.Manager
	nativeIDs []string
	quotas    *pluginquota.Manager
	scope     *runtimescope.Scope
	events    *observation.Bus
	eventHub  *events.Hub
	modules   []moduleInstance
	services  runtimeServices
	mux       *http.ServeMux
	closeOnce sync.Once
	closeErr  error
}

// Visit roots and prerequisites in declaration order, never in map order.
// Finish the whole graph check before running even the first constructor.
func orderModules(modules []RuntimeModule) ([]RuntimeModule, error) {
	byName := make(map[string]RuntimeModule, len(modules))
	for _, m := range modules {
		if m.Name == "" || strings.TrimSpace(m.Name) != m.Name || m.Init == nil {
			return nil, fmt.Errorf("invalid runtime module %q", m.Name)
		}
		if _, ok := byName[m.Name]; ok {
			return nil, fmt.Errorf("duplicate runtime module %q", m.Name)
		}
		byName[m.Name] = m
	}
	var ordered []RuntimeModule
	visiting, done := map[string]bool{}, map[string]bool{}
	var visit func(RuntimeModule) error
	visit = func(m RuntimeModule) error {
		if done[m.Name] {
			return nil
		}
		if visiting[m.Name] {
			return fmt.Errorf("runtime dependency cycle at %q", m.Name)
		}
		visiting[m.Name] = true
		for _, name := range m.Dependencies {
			dep, ok := byName[name]
			if !ok {
				return fmt.Errorf("runtime module %q requires missing module %q", m.Name, name)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		done[m.Name] = true
		ordered = append(ordered, m)
		return nil
	}
	for _, m := range modules {
		if err := visit(m); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

// Stage on a private mux. ServeMux is authoritative for pattern equivalence
// and conflicts, which go beyond byte-for-byte duplicate paths.
func stageHandler(mux *http.ServeMux, h runtimeHandler) (err error) {
	defer func() {
		if conflict := recover(); conflict != nil {
			err = fmt.Errorf("register runtime handler %q: %v", h.pattern, conflict)
		}
	}()
	mux.Handle(h.pattern, h.handler)
	return nil
}

func registerService[T any](slot **T, value *T, name string) error {
	if value == nil {
		return nil
	}
	if *slot != nil {
		return fmt.Errorf("duplicate runtime service %q", name)
	}
	*slot = value
	return nil
}

func (s *runtimeServices) merge(next runtimeServices) error {
	return errors.Join(
		registerService(&s.models, next.models, "models"),
		registerService(&s.memory, next.memory, "memory"),
		registerService(&s.features, next.features, "features"),
		registerService(&s.actions, next.actions, "actionscat"),
		registerService(&s.skills, next.skills, "skills"),
		registerService(&s.awareness, next.awareness, "awareness"),
		registerService(&s.stickers, next.stickers, "stickers"),
		registerService(&s.engine, next.engine, "engine"),
		registerService(&s.dispatcher, next.dispatcher, "dispatcher"),
		registerService(&s.platform, next.platform, "platform"),
		registerService(&s.usage, next.usage, "usage"),
	)
}

// An interface holding a typed nil is not a usable executor or handler.
// Check the value without invoking any methods on the registration.
func nilRegistration(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// Check the built-in producers before any dependent constructor can use
// their output. Tool-only and handler-only modules need no service slot.
func (s runtimeServices) validateOutput(name string) error {
	var missing bool
	switch name {
	case "models":
		missing = s.models == nil || s.models.router == nil || nilRegistration(s.models.vision)
	case "memory":
		missing = s.memory == nil || s.memory.Module == nil || s.memory.sessions == nil || s.memory.compactor == nil || s.memory.store == nil || s.memory.Groups == nil
	case "tools":
		missing = s.features == nil
	case "actionscat":
		missing = s.actions == nil
	case "skills":
		missing = s.skills == nil || s.skills.Store == nil
	case "awareness":
		missing = s.awareness == nil
	case "stickers":
		missing = s.stickers == nil || s.stickers.store == nil || s.stickers.summarizer == nil || s.stickers.stealer == nil
	case "agent":
		missing = s.engine == nil || s.dispatcher == nil
	case "platform":
		missing = s.platform == nil || s.platform.adapter == nil || s.platform.scheduled == nil
	case "storage-usage":
		missing = s.usage == nil
	}
	if missing {
		return errors.New("incomplete runtime service contribution")
	}
	return nil
}

func (c RuntimeContribution) stage(name string, deps *RuntimeDependencies, mux *http.ServeMux) error {
	if err := c.services.validateOutput(name); err != nil {
		return err
	}
	for _, close := range c.closers {
		if close == nil {
			return errors.New("nil runtime closer")
		}
	}
	for _, set := range [][]llm.ToolExecutor{c.tools, c.childTools, c.catalog} {
		for _, tool := range set {
			if nilRegistration(tool) {
				return errors.New("nil runtime tool")
			}
		}
	}
	for _, h := range c.handlers {
		if nilRegistration(h.handler) {
			return fmt.Errorf("nil runtime handler for %q", h.pattern)
		}
		if err := stageHandler(mux, h); err != nil {
			return err
		}
	}
	return deps.runtimeServices.merge(c.services)
}

func (a *runtimeAssembly) init(deps RuntimeDependencies, modules []RuntimeModule) error {
	a.scope = deps.scope
	a.events = observation.New(deps.scope)
	a.eventHub = events.New(deps.scope)
	deps.eventHub = a.eventHub
	complete := false
	defer func() {
		if !complete {
			_ = a.Close() // logged per owner; preserve the construction error
		}
	}()
	ordered, err := orderModules(modules)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	var tools, childTools, catalog []llm.ToolExecutor
	var definitions []pluginlife.Definition
	a.modules = make([]moduleInstance, len(ordered))
	for i, m := range ordered {
		owner := &a.modules[i]
		owner.name, owner.state = m.Name, moduleInitializing
		deps.events = a.events.ForOwner(m.Name)
		c, err := m.Init(deps)
		owner.closers = c.closers // ownership transfers before checking either error
		if err == nil {
			err = c.stage(m.Name, &deps, mux)
		}
		if err != nil {
			owner.state = moduleFailed
			return fmt.Errorf("runtime module %s: %w", m.Name, err)
		}
		catalog = append(catalog, c.catalog...)
		tools = append(tools, c.tools...)
		childTools = append(childTools, c.childTools...)
		owner.state = moduleActive
	}
	if deps.engine == nil {
		return errors.New("missing runtime engine")
	}
	if deps.db != nil {
		a.quotas, err = pluginquota.NewManager(deps.db, deps.dir, deps.instanceID)
		if err != nil {
			return err
		}
		builtins, tools, err := builtinPlugins(deps.runtimeHost, a.quotas, deps.engine)
		if err != nil {
			return err
		}
		definitions = builtins
		catalog = append(catalog, tools...)
	} else if deps.additionalPlugins != nil {
		definitions = deps.additionalPlugins()
	}
	a.nativeIDs, err = nativeDefinitionIDs(definitions)
	if err != nil {
		return err
	}
	toolBackup := deps.engine.BackupTools()
	rollbackTools := func() { deps.engine.RestoreTools(toolBackup) }
	// P1 validates schemas and duplicates across both scopes atomically. Never
	// flatten to maps first, or install a partial registry on a later failure.
	if err := deps.engine.InstallTools(tools, childTools); err != nil {
		rollbackTools()
		return fmt.Errorf("register instance tools: %w", err)
	}
	// The management projection is immutable once the instance is published.
	// Execution authority lives only in the generation-owned registry handles.
	for _, tool := range catalog {
		name := tool.Name()
		if deps.engine.ToolRegistry[name] != nil || deps.engine.SubagentTools[name] != nil {
			rollbackTools()
			return fmt.Errorf("duplicate native tool %s", name)
		}
		deps.engine.ToolRegistry[name] = tool
	}
	// Passive native services must also back management-only runtimes,
	// whose worker scope is born canceled. No worker or guest starts here.
	life := deps.scope.Lifetime()
	if !deps.enabled {
		life = context.Background()
	}
	a.lifecycle = pluginlife.NewDeferred(life, &pluginGeneration)
	configureNativePluginPersistence(a.lifecycle, deps.db, deps.instanceID, a.nativeIDs)
	if err := a.eventHub.BindLifecycle(a.lifecycle); err != nil {
		rollbackTools()
		return fmt.Errorf("bind runtime event hub: %w", err)
	}
	intents, err := loadNativePluginIntents(context.Background(), deps.db, deps.instanceID, a.nativeIDs)
	if err != nil {
		rollbackTools()
		return fmt.Errorf("load native plugin intents: %w", err)
	}
	for _, def := range definitions {
		enabled := true
		if def.Source == pluginlife.Native {
			enabled = intents[def.ID]
		}
		if err := a.lifecycle.Register(life, def, enabled); err != nil {
			rollbackTools()
			return fmt.Errorf("native plugin %s: %w", def.ID, err)
		}
	}
	deps.engine.InstallObservations(a.events.Publisher())
	a.services, a.mux = deps.runtimeServices, mux
	complete = true
	return nil
}

// Isolate each release, including a broken closer, so it cannot skip the
// remaining owners or prevent the generation from draining.
func closeResource(close func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic during cleanup: %v", v)
		}
	}()
	return close()
}

func (a *runtimeAssembly) Close() error {
	a.closeOnce.Do(func() {
		a.scope.Cancel()
		if a.lifecycle != nil {
			a.closeErr = errors.Join(a.closeErr, a.lifecycle.Close())
		}
		a.eventHub.Close()
		a.eventHub.Wait()
		a.events.Close()
		for i := len(a.modules) - 1; i >= 0; i-- {
			owner := &a.modules[i]
			if owner.state == moduleNew {
				continue
			}
			failed := owner.state == moduleFailed
			owner.state = moduleStopping
			for j := len(owner.closers) - 1; j >= 0; j-- {
				if owner.closers[j] == nil {
					continue // invalid registration, not an acquired resource
				}
				if err := closeResource(owner.closers[j]); err != nil {
					err = fmt.Errorf("close runtime module %s resource %d: %w", owner.name, j, err)
					a.scope.Log().Error(logs.SYSTEM, err.Error())
					a.closeErr = errors.Join(a.closeErr, err)
					failed = true
				}
			}
			owner.state = moduleStopped
			if failed {
				owner.state = moduleFailed
			}
		}
		a.scope.Wait()
	})
	return a.closeErr
}
