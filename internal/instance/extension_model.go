//go:build plugins

package instance

import (
	"context"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

// ModelExtensionAdapterConfig is the host-owned input for one controlled
// TypeScript model provider. It runs through the same Runtime lifecycle and
// public model service as the native provider. The Host only supplies the
// generic typed service binding; workload selection, endpoint and credentials
// stay inside the plugin and its authorized capabilities.
type ModelExtensionAdapterConfig struct {
	Runtime      *Runtime
	Capabilities *modelts.Capabilities

	Identity            pluginpoc.ExtensionIdentity
	Version             string
	Source              pluginlife.Source
	Spec                pluginpoc.ExtensionSpec
	Script              pluginpoc.ControlledScript
	GrantedCapabilities []string
	OnStart             func(*pluginpoc.Extension)
}

// RegisterControlledModel installs an explicitly authorized, digest-pinned
// definition on the current live instance only. No credentials, script or
// authorization are inherited by a rebuilt runtime.
func (m *Manager) RegisterControlledModel(ctx context.Context, cfg ModelExtensionAdapterConfig) error {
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
	def, err := NewControlledModelDefinition(cfg)
	if err != nil {
		return err
	}
	return rt.assembly.lifecycle.Register(ctx, def, true)
}

type modelExtensionState struct {
	runtime  *Runtime
	identity pluginpoc.ExtensionIdentity
}

func (s *modelExtensionState) validateHost(run *pluginlife.Run) error {
	if s == nil || s.runtime == nil || run == nil {
		return pluginpoc.ErrDenied
	}
	rt := s.runtime
	if rt.Engine == nil || rt.assembly == nil || rt.assembly.lifecycle == nil ||
		rt.Engine.InstanceID == "" || s.identity.Instance != rt.Engine.InstanceID ||
		s.identity.PluginID == "" || run.ID() != s.identity.PluginID {
		return pluginpoc.ErrDenied
	}
	if s.identity.Generation != 0 && s.identity.Generation != run.Generation {
		return pluginpoc.ErrDenied
	}
	if !rt.assembly.lifecycle.OwnsRun(run) {
		return pluginpoc.ErrDenied
	}
	return nil
}

var modelExtensionOperations = []string{"snapshot", "resolve", "chat", "stream", "embed"}

// NewControlledModelDefinition builds one pluginlife definition that provides
// the public model service from a pinned TypeScript fixture. The guest still
// declares all five operations; the Host binds the typed modelservice contract
// to that declaration instead of exposing a JSON-only approximation.
func NewControlledModelDefinition(cfg ModelExtensionAdapterConfig) (pluginlife.Definition, error) {
	if cfg.Runtime == nil || cfg.Runtime.Engine == nil || cfg.Runtime.Engine.InstanceID == "" ||
		cfg.Runtime.assembly == nil || cfg.Runtime.assembly.lifecycle == nil ||
		cfg.Capabilities == nil || !cfg.Capabilities.Owns(cfg.Identity) || cfg.Identity.Instance != cfg.Runtime.Engine.InstanceID ||
		len(cfg.Spec.ProvidesServices) != 1 {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	// Publishing an incomplete model provider would wake consumers even
	// though the guest cannot perform its declared operations.
	for _, name := range cfg.Spec.Capabilities {
		if !slices.Contains(cfg.GrantedCapabilities, name) {
			return pluginlife.Definition{}, pluginpoc.ErrDenied
		}
	}
	service := cfg.Spec.ProvidesServices[0]
	if service.Name != modelservice.Name ||
		!slices.Equal(slices.Sorted(slices.Values(service.Operations)), slices.Sorted(slices.Values(modelExtensionOperations))) {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	state := &modelExtensionState{runtime: cfg.Runtime, identity: cfg.Identity}
	def, err := pluginpoc.NewExtensionDefinition(pluginpoc.ExtensionConfig{
		Identity:            cfg.Identity,
		Version:             cfg.Version,
		Source:              cfg.Source,
		Spec:                cfg.Spec,
		Script:              cfg.Script,
		Gate:                cfg.Capabilities.Gate(),
		GrantedCapabilities: slices.Clone(cfg.GrantedCapabilities),
		OnStart:             cfg.OnStart,
		BindService: func(ctx context.Context, run *pluginlife.Run, ext *pluginpoc.Extension, provided pluginpoc.ExtensionServiceSpec) (bool, error) {
			if provided.Name != modelservice.Name {
				return false, nil
			}
			if err := cfg.Capabilities.Provide(run, ext, cfg.Runtime.Engine.TokenUsage, cfg.Runtime.Scope.Log()); err != nil {
				return false, err
			}
			return true, nil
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
