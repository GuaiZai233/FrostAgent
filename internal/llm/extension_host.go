package llm

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// ExtensionHost is the controlled host seam for ordinary extension tools
// shared by Go and trusted TS adapters. It does not expose the raw registry:
// every registered tool is wrapped with instance, run, switch and grant checks.
type ExtensionHost struct {
	engine *Engine
}

// ExtensionHost returns the ordinary extension registration and authorization
// seam for this engine. Adapters publish returned groups only through their
// owning pluginlife Run.
func (e *Engine) ExtensionHost() *ExtensionHost {
	return &ExtensionHost{engine: e}
}

// Resolve returns the current foreground run when this context may use an
// ordinary extension tool. Temporary, mock, proactive and subagent contexts
// are never extension hosts.
func (h *ExtensionHost) Resolve(ctx context.Context) (RunContext, bool) {
	if h == nil || h.engine == nil {
		return RunContext{}, false
	}
	return h.engine.resolveForegroundExtension(ctx)
}

// Prepare stages one extension generation with host policy checks stacked on
// top of the adapter's own live grant/scope Check. The group is invisible
// until Publish validates the whole competing-name set atomically.
func (h *ExtensionHost) Prepare(owner toolruntime.ExtensionOwner, registrations ...toolruntime.ExtensionRegistration) (*toolruntime.PluginGroup, error) {
	e := h.engine
	if e == nil || e.toolRegistry == nil || e.InstanceID == "" || owner.Instance == "" || owner.Instance != e.InstanceID {
		return nil, toolruntime.ErrInvalid
	}
	if len(registrations) == 0 {
		return nil, toolruntime.ErrInvalid
	}
	wrapped := make([]toolruntime.ExtensionRegistration, len(registrations))
	for index, registration := range registrations {
		if registration.Check == nil {
			return nil, toolruntime.ErrInvalid
		}
		name := registration.Tool.Definition.Name
		grant := registration.Check
		// The closure captures only immutable registration data and the engine
		// policy seam. No caller context or authority is retained.
		wrapped[index] = toolruntime.ExtensionRegistration{
			Tool: registration.Tool,
			Check: func(ctx context.Context) error {
				if !e.ToolEnabled(name) {
					return toolruntime.ErrUnavailable
				}
				if _, ok := e.resolveForegroundExtension(ctx); !ok {
					return toolruntime.ErrUnavailable
				}
				return grant(ctx)
			},
		}
	}
	return e.toolRegistry.PrepareExtension(owner, wrapped...)
}

// PrepareExtension is the convenience form of ExtensionHost.Prepare.
func (e *Engine) PrepareExtension(owner toolruntime.ExtensionOwner, registrations ...toolruntime.ExtensionRegistration) (*toolruntime.PluginGroup, error) {
	return e.ExtensionHost().Prepare(owner, registrations...)
}

func (e *Engine) resolveForegroundExtension(ctx context.Context) (RunContext, bool) {
	if e == nil || e.InstanceID == "" {
		return RunContext{}, false
	}
	run, ok := RunContextFromContext(ctx)
	child, _ := ctx.Value(subagentCatalogKey{}).(bool)
	if !ok || child || run.Mock || run.Proactive || run.TempChat != nil || run.InstanceID != e.InstanceID || !e.validToolRun(ctx, run) {
		return RunContext{}, false
	}
	return run, true
}
