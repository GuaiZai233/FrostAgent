//go:build plugins

package instance

import (
	"context"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/agentservice/agentts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// AgentExtensionAdapterConfig is limited to a live instance and a reviewed
// artifact. Neither an approval nor a task grant is inherited on replacement.
type AgentExtensionAdapterConfig struct {
	Runtime             *Runtime
	Identity            pluginpoc.ExtensionIdentity
	Script              pluginpoc.ControlledScript
	Spec                pluginpoc.ExtensionSpec
	GrantedCapabilities []string
	Gate                *pluginpoc.CapabilityGate
}

// RegisterControlledAgent grants a reviewed provider access only to the
// current runtime. Rebuilding the instance requires explicit registration.
func (m *Manager) RegisterControlledAgent(ctx context.Context, cfg AgentExtensionAdapterConfig) error {
	i, err := m.lookup(cfg.Identity.Instance)
	if err != nil {
		return err
	}
	i.mu.RLock()
	rt := i.runtime
	i.mu.RUnlock()
	if rt == nil || rt.Scope == nil || (cfg.Runtime != nil && cfg.Runtime != rt) {
		return pluginpoc.ErrDenied
	}
	done, ok := rt.Scope.Enter()
	if !ok {
		return pluginlife.ErrRetired
	}
	defer done()
	cfg.Runtime = rt
	def, err := NewControlledAgentDefinition(cfg)
	if err != nil {
		return err
	}
	return rt.assembly.lifecycle.Register(ctx, def, true)
}

func NewControlledAgentDefinition(cfg AgentExtensionAdapterConfig) (pluginlife.Definition, error) {
	rt := cfg.Runtime
	if rt == nil || rt.Scope == nil || rt.assembly == nil || rt.assembly.lifecycle == nil || rt.security == nil ||
		rt.Scope != rt.assembly.scope || cfg.Identity.Instance != rt.Scope.InstanceID() || len(cfg.Spec.ProvidesServices) != 1 {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	provided := cfg.Spec.ProvidesServices[0]
	if provided.Name != agentservice.Name || len(provided.Operations) != 1 || len(cfg.Spec.Events) != 0 || len(cfg.Spec.Tools) != 0 {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	var authorize func(context.Context, string) error
	var capability string
	switch provided.Operations[0] {
	case "scheduled":
		capability = agentts.QueryCapability
	case "dialogue":
		capability = agentts.DialogueCapability
		authorize = agentts.AuthorizeDialogueCall
	default:
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	if cfg.Gate == nil || !slices.Equal(cfg.Spec.Capabilities, []string{capability}) || !slices.Equal(cfg.GrantedCapabilities, cfg.Spec.Capabilities) {
		return pluginlife.Definition{}, pluginpoc.ErrDenied
	}
	assembly, controller := rt.assembly, rt.security
	def, err := assembly.controlledDefinition(pluginpoc.ExtensionConfig{
		Identity: cfg.Identity, Script: cfg.Script, Spec: cfg.Spec,
		GrantedCapabilities: cfg.GrantedCapabilities, Gate: cfg.Gate,
		BindDependency: agentts.BindDependency, AuthorizeCall: authorize,
		BindService: func(_ context.Context, run *pluginlife.Run, ext *pluginpoc.Extension, _ pluginpoc.ExtensionServiceSpec) (bool, error) {
			if capability == agentts.DialogueCapability {
				provider := agentts.DialogueProvider{
					Scope: assembly.scope, Controller: controller, Client: rt.agentBilling,
					Tools: assembly.dialogueTools,
				}
				return true, provider.Provide(run, ext)
			}
			return true, agentts.Provide(run, ext, cfg.Identity.Instance, controller, assembly.scope.Log())
		},
	})
	if err != nil {
		return pluginlife.Definition{}, err
	}
	activate := def.Activate
	def.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		if rt.assembly != assembly || rt.Scope != assembly.scope || rt.security != controller {
			return pluginpoc.ErrDenied
		}
		if err := assembly.validateExtension(run, cfg.Identity); err != nil {
			return err
		}
		return activate(ctx, run)
	}
	return def, nil
}

// Only ordinary extensions with their own live session/actor policy participate.
// The request gets no native grants, platform hooks or official run context.
func (a *runtimeAssembly) dialogueTools(ctx context.Context, turn agentservice.DialogueTurn) (context.Context, *toolruntime.Snapshot) {
	identity := foregroundIdentity{
		instance: a.scope.InstanceID(), session: turn.SessionID, platform: turn.Actor.Platform, actor: turn.Actor.UserID,
		routePlatform: turn.Scope.Platform, group: turn.Scope.GroupID, request: new(foregroundRequest),
	}
	resolve := func(context.Context) (foregroundIdentity, bool) {
		return identity, turn.Live() == nil
	}
	return a.tools.Snapshot(context.WithValue(ctx, foregroundKey{a}, resolve), func(_ context.Context, name string) bool {
		return a.tools.HasExtension(name)
	})
}
