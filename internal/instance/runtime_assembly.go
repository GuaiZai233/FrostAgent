package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

var pluginGeneration atomic.Uint64

// Only a trusted request adapter can resolve a live foreground turn. Neither
// the plugin payload nor a tool call ID carries this authority.
type foregroundIdentity struct {
	instance, session, platform, actor string
	epoch                              uint64
	routePlatform, group               string
	request                            *foregroundRequest
}

// An engine-free adapter attaches one immutable grant per request. Replacing
// the grant (even for the same actor and RunContext) requires a new snapshot.
type foregroundRequest struct {
	native func(string) bool // Live, per-tool permission, separate from extension access.
}

type runtimeAssembly struct {
	scope        *runtimescope.Scope
	lifecycle    *pluginlife.Manager
	events       *observation.Bus
	eventHub     *events.Hub
	tools        *toolruntime.Registry
	foreground   func(context.Context) (foregroundIdentity, bool)
	quotas       *pluginquota.Manager
	nativeIDs    []string
	protectedIDs []string
	closers      []runtimeCloser
	closeOnce    sync.Once
	closeErr     error
}

func newAssembly(scope *runtimescope.Scope) *runtimeAssembly {
	return &runtimeAssembly{scope: scope, events: observation.New(scope), eventHub: events.New(scope)}
}

// Only the private candidate sees these registrations. The host does not keep
// a second dependency graph or a copy of the plugin manager's run states.
type runtimeBuild struct {
	runtimeHost
	*Runtime
	managedPlugins             bool // Select the legacy approved packages independently of the agent.
	tools, childTools, catalog []llm.ToolExecutor
	handlers                   []runtimeHandler
}

type runtimeCloser struct {
	name    string
	release func() error
}

type runtimeHandler struct {
	pattern string
	handler http.Handler
}

func (b *runtimeBuild) handle(pattern string, handler http.Handler) {
	b.handlers = append(b.handlers, runtimeHandler{pattern, handler})
}

func (b *runtimeBuild) onClose(name string, release func()) {
	if release == nil {
		b.assembly.own(name, nil)
		return
	}
	b.assembly.own(name, func() error { release(); return nil })
}

func (a *runtimeAssembly) own(name string, release func() error) {
	a.closers = append(a.closers, runtimeCloser{name: name, release: release})
}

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

// ServeMux is authoritative for pattern equivalence, including wildcards.
func stageHandler(mux *http.ServeMux, h runtimeHandler) (err error) {
	if nilRegistration(h.handler) {
		return fmt.Errorf("nil runtime handler for %q", h.pattern)
	}
	defer func() {
		if conflict := recover(); conflict != nil {
			err = fmt.Errorf("register runtime handler %q: %v", h.pattern, conflict)
		}
	}()
	mux.Handle(h.pattern, h.handler)
	return nil
}

func (b *runtimeBuild) prepare(configure func(*runtimeBuild) error) error {
	a := b.assembly
	quota, err := pluginquota.NewManager(b.db, b.dir, b.instanceID)
	if err != nil {
		return err
	}
	a.quotas = quota
	if configure != nil {
		if err := configure(b); err != nil {
			return err
		}
	}
	for _, closer := range a.closers {
		if closer.release == nil {
			return fmt.Errorf("nil runtime closer for %q", closer.name)
		}
	}
	if b.Engine == nil {
		a.tools = toolruntime.NewRegistryWithRequestPolicy(a.bindForeground)
	} else {
		a.tools = new(toolruntime.Registry) // Engine snapshots already capture their turn and subagent policy.
	}
	if err := a.tools.BindInstance(b.instanceID); err != nil {
		return err
	}
	registry, err := builtinPlugins(b.runtimeHost, quota, b.Runtime)
	if err != nil {
		return err
	}
	b.handlers = append(b.handlers, registry.handlers...)
	b.hostManagement()
	mux := http.NewServeMux()
	var lockPolicies []func(method, path string) bool
	for _, h := range b.handlers {
		if err := stageHandler(mux, h); err != nil {
			return err
		}
		if policy, ok := h.handler.(interface {
			ReleasesOperationLock(method, path string) bool
		}); ok {
			lockPolicies = append(lockPolicies, policy.ReleasesOperationLock)
		}
	}
	if len(lockPolicies) > 0 {
		b.releaseOperationLock = func(method, path string) bool {
			for _, policy := range lockPolicies {
				if policy(method, path) {
					return true
				}
			}
			return false
		}
	}
	a.protectedIDs, err = nativeDefinitionIDs(registry.all)
	if err != nil {
		return err
	}
	a.nativeIDs, err = nativeDefinitionIDs(registry.registered)
	if err != nil {
		return err
	}
	complete := false
	if b.Engine != nil {
		b.catalog = append(b.catalog, registry.catalog...)
		engine := b.Engine
		backup := engine.BackupTools()
		defer func() {
			if !complete {
				engine.RestoreTools(backup)
			}
		}()
		if err := b.installTools(); err != nil {
			return err
		}
		host := engine.ExtensionHost()
		a.foreground = func(ctx context.Context) (foregroundIdentity, bool) {
			run, ok := host.Resolve(ctx)
			return foregroundIdentity{
				instance: run.InstanceID, session: run.SessionID, epoch: run.Epoch,
				platform: run.ActorPlatform, actor: run.ActorUserID,
			}, ok
		}
	} else {
		// Registration is independent of a foreground consumer. In its absence
		// nothing may discover or execute an ordinary extension tool.
		a.tools.SetExtensionHostPolicy(llm.ReservedExtensionHostTool)
		foreground := func(ctx context.Context) bool {
			_, _, _, ok := a.resolveForeground(ctx)
			return ok
		}
		a.tools.SetExtensionAccessPolicy(toolruntime.ExtensionAccessPolicy{
			Foreground: foreground,
			Execute: func(ctx context.Context, name string) bool {
				return foreground(ctx) && a.toolEnabled(name)
			},
		})
	}
	if err := b.register(registry.registered); err != nil {
		return err
	}
	if b.Engine != nil {
		b.Engine.InstallObservations(a.events.Publisher())
	}
	b.Handler = mux
	complete = true
	return nil
}

func (a *runtimeAssembly) toolEnabled(name string) bool {
	return llm.ToolEnabledForScope(a.scope, name)
}

// A trusted adapter may attach one foreground request to this assembly only.
// A revoked attachment must not fall back to a different foreground source.
type foregroundKey struct{ assembly *runtimeAssembly }

func (a *runtimeAssembly) foregroundTurn(ctx context.Context) (foregroundIdentity, bool) {
	if ctx == nil || ctx.Err() != nil || a.scope.Lifetime().Err() != nil {
		return foregroundIdentity{}, false
	}
	resolve, ok := ctx.Value(foregroundKey{a}).(func(context.Context) (foregroundIdentity, bool))
	if !ok {
		resolve = a.foreground
	}
	if resolve == nil {
		return foregroundIdentity{}, false
	}
	turn, ok := resolve(ctx)
	return turn, ok && turn.instance == a.scope.InstanceID() && turn.session != "" && turn.actor != ""
}

// bindForeground pins both the original attachment and its lifetime. A derived
// context can inherit a snapshot key while replacing the trusted turn values.
// Continue to resolve both grants live, including during plugin callbacks.
func (a *runtimeAssembly) bindForeground(original context.Context) toolruntime.Policy {
	first, ok := a.foregroundTurn(original)
	if !ok || first.request == nil {
		return nil
	}
	matches := func(ctx context.Context) bool {
		turn, ok := a.foregroundTurn(ctx)
		return ok && turn == first
	}
	return func(ctx context.Context, _ string) bool {
		return llm.SameToolRequest(original, ctx) && matches(original) && matches(ctx)
	}
}

// Ordinary extension grants additionally require the actor's platform.
func (a *runtimeAssembly) resolveForeground(ctx context.Context) (string, string, string, bool) {
	turn, ok := a.foregroundTurn(ctx)
	return turn.session, turn.platform, turn.actor, ok && turn.platform != ""
}

func (b *runtimeBuild) installTools() error {
	for _, set := range [][]llm.ToolExecutor{b.tools, b.childTools, b.catalog} {
		for _, tool := range set {
			if nilRegistration(tool) {
				return errors.New("nil runtime tool")
			}
		}
	}
	if err := b.Engine.InstallToolsInto(b.assembly.tools, b.tools, b.childTools); err != nil {
		return fmt.Errorf("register instance tools: %w", err)
	}
	// Only the installed handles grant execution. The management projection
	// is immutable after publication, including when a plugin stops.
	for _, tool := range b.catalog {
		name := tool.Name()
		if b.Engine.ToolRegistry[name] != nil || b.Engine.SubagentTools[name] != nil {
			return fmt.Errorf("duplicate native tool %s", name)
		}
		b.Engine.ToolRegistry[name] = tool
	}
	return nil
}

func (b *runtimeBuild) register(defs []pluginlife.Definition) error {
	a := b.assembly
	life := b.Scope.Lifetime()
	if !b.enabled {
		// Management-only scopes are canceled. Keep passive services available
		// until Close without starting background workers or guests.
		life = context.Background()
	}
	a.lifecycle = pluginlife.NewDeferred(life, &pluginGeneration)
	configureNativePluginPersistence(a.lifecycle, b.db, b.instanceID, a.nativeIDs)
	if err := a.eventHub.BindLifecycle(a.lifecycle); err != nil {
		return fmt.Errorf("bind runtime event hub: %w", err)
	}
	intents, err := loadNativePluginIntents(context.Background(), b.db, b.instanceID, a.protectedIDs)
	if err != nil {
		return fmt.Errorf("load native plugin intents: %w", err)
	}
	for _, def := range defs {
		enabled := def.Source != pluginlife.Native || intents[def.ID]
		if err := a.lifecycle.Register(life, def, enabled); err != nil {
			return fmt.Errorf("native plugin %s: %w", def.ID, err)
		}
	}
	return nil
}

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
		for i := len(a.closers) - 1; i >= 0; i-- {
			closer := a.closers[i]
			if closer.release == nil {
				continue
			}
			if err := closeResource(closer.release); err != nil {
				err = fmt.Errorf("close runtime %s: %w", closer.name, err)
				a.scope.Log().Error(logs.SYSTEM, err.Error())
				a.closeErr = errors.Join(a.closeErr, err)
			}
		}
		a.scope.Wait()
	})
	return a.closeErr
}
