//go:build plugins

package instance

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"

	// Typed bindings for TS consumers.
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
)

// ExtensionAdapterConfig is the host-owned input for one controlled
// TypeScript extension definition. Identity, spec, digest-pinned script and
// explicit capability grants are validated by pluginpoc. The instance adapter
// only adds the ordinary tool publication seam on the runtime registry.
type ExtensionAdapterConfig struct {
	// Runtime owns one registry, scope, event Hub and lifecycle manager.
	// Scope and Hub are the host's claimed bindings. Activation checks they are the
	// exact objects owned by this Runtime and the Run belongs to its lifecycle.
	Runtime *Runtime
	Scope   *runtimescope.Scope
	Hub     *events.Hub
	Gate    *pluginpoc.CapabilityGate

	Identity            pluginpoc.ExtensionIdentity
	Version             string
	Source              pluginlife.Source
	Spec                pluginpoc.ExtensionSpec
	Script              pluginpoc.ControlledScript
	GrantedCapabilities []string

	// SessionAllowed is the host's explicit authorization for one resolved
	// foreground session/actor. Nil denies every call (fail closed). Calls with
	// a missing session ID, actor platform or actor user ID are always denied
	// before this callback runs. Both catalog visibility and execution require
	// it; the callback receives only host-owned identity fields.
	SessionAllowed func(ctx context.Context, sessionID, actorPlatform, actorUserID string) bool

	// ModelVisible is an optional independent catalog policy. When nil, the
	// normal registration Check decides visibility (foreground run, live
	// generation, tool switch, session grant and adapter grant). When provided
	// it can further restrict or show catalog entries independently of the
	// instance tool switch; execution still revalidates the full Check on every
	// call. Foreground session policy and live-generation checks are always
	// enforced around it.
	ModelVisible func(ctx context.Context, ext *pluginpoc.Extension, tool string) bool

	// OnStart is an optional host observation seam called after activation
	// prepares its declaration and host publication hooks.
	OnStart func(*pluginpoc.Extension)
}

// extensionAdapterState survives across generations of one definition so an
// exact replacement can present the previous generation's handles without a
// mutex in the graph-lock publication callback.
type extensionAdapterState struct {
	runtime        *Runtime
	assembly       *runtimeAssembly
	claimedScope   *runtimescope.Scope
	claimedHub     *events.Hub
	identity       pluginpoc.ExtensionIdentity
	sessionAllowed func(ctx context.Context, sessionID, actorPlatform, actorUserID string) bool
	current        atomic.Pointer[extensionAdapterPublication]
}

type extensionAdapterPublication struct {
	run     *pluginlife.Run
	ext     *pluginpoc.Extension
	handles []toolruntime.Handle
	byName  map[string]toolruntime.Handle
}

type extensionAdapterTool struct {
	name   string
	handle atomic.Pointer[toolruntime.Handle]
}

// Storage ownership follows the plugin ID, not the service name or source.
// Reserve omitted native plugins and managed artifacts even when the graph
// has no definition for them (including while an artifact is uninstalled).
func (a *runtimeAssembly) controlledDefinition(cfg pluginpoc.ExtensionConfig) (pluginlife.Definition, error) {
	id := cfg.Identity.PluginID
	// The agent definitions are not in the default distribution's intent
	// catalog yet. Do not let an extension claim their storage in the meantime.
	if id == llm.AgentPluginID || id == agentservice.ConsumerID || slices.Contains(a.protectedIDs, id) || pluginbackup.IsManagedPluginRecord(pluginbackup.MiddlewareID, id) {
		return pluginlife.Definition{}, pluginpoc.ErrDenied
	}
	return pluginpoc.NewExtensionDefinition(cfg)
}

// NewControlledExtensionDefinition builds one pluginlife definition that runs
// a pinned TypeScript fixture and publishes its declared tools through the
// runtime's ordinary extension host. The returned definition owns only its own
// generation: failures, aborts and conflicts leave an existing healthy
// generation, its tools and its capability grant untouched.
func NewControlledExtensionDefinition(cfg ExtensionAdapterConfig) (pluginlife.Definition, error) {
	rt := cfg.Runtime
	if rt == nil || rt.Scope == nil || rt.assembly == nil || rt.assembly.tools == nil ||
		rt.assembly.eventHub == nil || rt.assembly.lifecycle == nil ||
		cfg.Scope == nil || cfg.Hub == nil || cfg.Identity.Instance == "" ||
		cfg.Identity.Instance != cfg.Scope.InstanceID() || cfg.SessionAllowed == nil {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	// Ordinary JSON services cannot issue model snapshots or authorize agent
	// tasks. These contracts require a typed binding with host-owned grants.
	for _, service := range cfg.Spec.ProvidesServices {
		if service.Name == modelservice.Name || service.Name == agentservice.Name {
			return pluginlife.Definition{}, pluginpoc.ErrDenied
		}
	}
	// The actual host objects always come from one Runtime. The caller's
	// claimed Scope/Hub are checked against them, together with the Run's
	// lifecycle ownership, before activation can grant capabilities or publish
	// tools. Keeping that check in Activate preserves a rejecting definition
	// for mismatched inputs instead of silently substituting a matching host.
	state := &extensionAdapterState{
		runtime:        rt,
		assembly:       rt.assembly,
		claimedScope:   cfg.Scope,
		claimedHub:     cfg.Hub,
		identity:       cfg.Identity,
		sessionAllowed: cfg.SessionAllowed,
	}
	modelVisible := cfg.ModelVisible
	var bindDependency func(*pluginlife.Run, string) pluginpoc.ExtensionClient
	if slices.Contains(cfg.Spec.RequiresServices, modelservice.Name) || slices.Contains(cfg.Spec.OptionalServices, modelservice.Name) {
		bindDependency = modelts.BindDependency
	}
	def, err := state.assembly.controlledDefinition(pluginpoc.ExtensionConfig{
		Identity:            cfg.Identity,
		Version:             cfg.Version,
		Source:              cfg.Source,
		Spec:                cfg.Spec,
		Script:              cfg.Script,
		Hub:                 state.assembly.eventHub,
		Gate:                cfg.Gate,
		GrantedCapabilities: slices.Clone(cfg.GrantedCapabilities),
		OnStart:             cfg.OnStart,
		AuthorizeCall:       state.authorizeCall,
		BindDependency:      bindDependency,
		PrepareHost: func(_ context.Context, run *pluginlife.Run, ext *pluginpoc.Extension) (func(context.Context, *pluginlife.Run) error, error) {
			return state.prepareHost(run, ext, modelVisible)
		},
	})
	if err != nil {
		return pluginlife.Definition{}, err
	}
	activate := def.Activate
	def.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		if err := state.validateHost(run); err != nil {
			return err
		}
		return activate(ctx, run)
	}
	return def, nil
}

// validateHost rejects a definition whose host claims came from another
// Runtime (including a rebuilt Runtime with the same instance ID) or whose Run
// belongs to a different lifecycle graph. Missing identities and pointers never
// fall back to a global registry; they fail closed.
func (s *extensionAdapterState) validateHost(run *pluginlife.Run) error {
	if s == nil || s.runtime == nil || s.assembly == nil || s.runtime.assembly != s.assembly ||
		s.claimedScope != s.runtime.Scope || s.claimedScope != s.assembly.scope || s.claimedHub != s.assembly.eventHub {
		return pluginpoc.ErrDenied
	}
	return s.assembly.validateExtension(run, s.identity)
}

func (a *runtimeAssembly) validateExtension(run *pluginlife.Run, identity pluginpoc.ExtensionIdentity) error {
	if a == nil || a.scope == nil || a.scope.Lifetime().Err() != nil || a.lifecycle == nil || run == nil ||
		identity.Instance == "" || identity.Instance != a.scope.InstanceID() ||
		identity.PluginID == "" || identity.PluginID != run.ID() ||
		(identity.Generation != 0 && identity.Generation != run.Generation) || !a.lifecycle.OwnsRun(run) {
		return pluginpoc.ErrDenied
	}
	return nil
}

// checkSession is the explicit fail-closed session/actor gate for both catalog
// visibility and execution. It requires a resolvable foreground run, nonempty
// session and actor identity, a live generation, and the host callback's
// approval.
func (s *extensionAdapterState) checkSession(ctx context.Context, ext *pluginpoc.Extension) error {
	if s == nil || s.assembly == nil || ext == nil || !ext.Valid() {
		return toolruntime.ErrUnavailable
	}
	session, platform, actor, ok := s.assembly.resolveForeground(ctx)
	if !ok {
		return toolruntime.ErrUnavailable
	}
	if s.sessionAllowed == nil || !s.sessionAllowed(ctx, session, platform, actor) {
		return toolruntime.ErrUnavailable
	}
	return nil
}

// authorizeCall binds guest tool entry to the exact live registration handle.
// A saved *Extension pointer, a stale request, a queued invocation after a
// disable/replacement and any direct CallTool outside an admitted toolruntime
// invocation all fail CheckExtensionCall and are denied before the VM or bridge
// can act. Service and event dispatch keep their own lifecycle/grant checks.
func (s *extensionAdapterState) authorizeCall(ctx context.Context, operation string) error {
	toolName, ok := strings.CutPrefix(operation, "tool:")
	if !ok {
		return nil
	}
	current := s.current.Load()
	if current == nil {
		return pluginpoc.ErrDenied
	}
	handle, ok := current.byName[toolName]
	if !ok || handle.ID() == 0 {
		return pluginpoc.ErrDenied
	}
	if err := handle.CheckExtensionCall(ctx); err != nil {
		return pluginpoc.ErrDenied
	}
	return nil
}

func (s *extensionAdapterState) prepareHost(run *pluginlife.Run, ext *pluginpoc.Extension, modelVisible func(context.Context, *pluginpoc.Extension, string) bool) (func(context.Context, *pluginlife.Run) error, error) {
	if s == nil || run == nil || ext == nil {
		return nil, pluginpoc.ErrDenied
	}
	if err := s.validateHost(run); err != nil {
		return nil, err
	}
	if ext.Identity().Instance != s.identity.Instance || ext.Identity().PluginID != run.ID() {
		return nil, pluginpoc.ErrDenied
	}
	tools := ext.Tools()
	if len(tools) == 0 {
		return nil, nil
	}
	entries := make([]*extensionAdapterTool, len(tools))
	registrations := make([]toolruntime.ExtensionRegistration, len(tools))
	for index, definition := range tools {
		entry := &extensionAdapterTool{name: definition.Name}
		entries[index] = entry
		toolName := definition.Name
		execute := func(ctx context.Context, call core.ToolCall) (core.ToolExecutionResult, error) {
			handle := entry.handle.Load()
			if handle == nil {
				return core.ToolExecutionResult{}, toolruntime.ErrUnavailable
			}
			// Revalidate the exact executing registration and request policy on
			// every call. CallTool repeats the same guard before entering the VM,
			// after acquiring its gate, before each bridge side effect and before
			// accepting a result, so no path can bypass authorization.
			if err := handle.CheckExtensionCall(ctx); err != nil {
				return core.ToolExecutionResult{}, err
			}
			output, err := ext.CallTool(ctx, toolName, call.Function.Arguments)
			if err != nil {
				return core.ToolExecutionResult{}, err
			}
			return core.ToolExecutionResult{Content: output}, nil
		}
		var visible func(context.Context) bool
		if modelVisible != nil {
			visible = func(ctx context.Context) bool {
				if s.checkSession(ctx, ext) != nil {
					return false
				}
				return modelVisible(ctx, ext, toolName)
			}
		}
		registrations[index] = toolruntime.ExtensionRegistration{
			Tool: core.ToolBinding{
				Definition: definition,
				Execute:    execute,
			},
			Check: func(ctx context.Context) error {
				return s.checkSession(ctx, ext)
			},
			ModelVisible: visible,
		}
	}
	owner := toolruntime.ExtensionOwner{
		Instance:   ext.Identity().Instance,
		ID:         ext.Identity().PluginID,
		Generation: run.Generation,
	}
	group, err := s.assembly.tools.PrepareExtension(owner, registrations...)
	if err != nil {
		return nil, err
	}
	handles := make([]toolruntime.Handle, len(entries))
	byName := make(map[string]toolruntime.Handle, len(entries))
	for index, entry := range entries {
		handle := group.Handle(entry.name)
		if handle.ID() == 0 {
			return nil, toolruntime.ErrInvalid
		}
		entry.handle.Store(&handle)
		handles[index] = handle
		byName[entry.name] = handle
	}
	publication := &extensionAdapterPublication{run: run, ext: ext, handles: handles, byName: byName}
	if err := run.Own(func() error {
		for _, handle := range handles {
			handle.Dispose()
		}
		s.current.CompareAndSwap(publication, nil)
		return nil
	}); err != nil {
		return nil, err
	}
	return func(publishCtx context.Context, prior *pluginlife.Run) error {
		current := s.current.Load()
		var previous []toolruntime.Handle
		if prior != nil {
			if current == nil || current.run != prior {
				return toolruntime.ErrConflict
			}
			previous = slices.Clone(current.handles)
		} else if current != nil {
			return toolruntime.ErrConflict
		}
		return group.Publish(publishCtx, previous, func() {
			s.current.Store(publication)
		})
	}, nil
}
