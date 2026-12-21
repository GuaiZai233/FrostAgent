package llm

import (
	"context"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// hostReservedExtensionTools is the host assembly compatibility list of
// business tool names that ordinary extensions may never occupy. It is kept
// here, outside the generic toolruntime layer, and includes capabilities that
// are currently unregistered or inactive so a later activation cannot be
// shadowed. New business reservations are added by the host assembly.
var hostReservedExtensionTools = map[string]struct{}{
	"actionscat":                 {},
	"balance_query":              {},
	"ban_user":                   {},
	"create_scheduled_task":      {},
	"execute_command":            {},
	"get_frostagent_info":        {},
	"ignore_enforce_sticker":     {},
	"import_received_file":       {},
	"inspect_message_image":      {},
	"load_skill":                 {},
	"mcp":                        {},
	"memory":                     {},
	"override_frostagent_config": {},
	"plugin":                     {},
	"qq":                         {},
	"qq_extend_messages":         {},
	"read_skill_resource":        {},
	"read_tool_history":          {},
	"run_skill":                  {},
	"sandbox_read_file":          {},
	"sandbox_write_file":         {},
	"search_chat_history":        {},
	"search_memory":              {},
	"send_message":               {},
	"send_rich_image":            {},
	"send_sticker":               {},
	"stay_silent":                {},
	"steal_sticker":              {},
	"time_sleep":                 {},
	"use_subagent":               {},
}

func reservedExtensionHostTool(name string) bool {
	if _, ok := hostReservedExtensionTools[name]; ok {
		return true
	}
	return strings.HasPrefix(name, "actionscat_")
}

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
		// policy seam. No caller context or authority is retained. The adapter
		// grant may block, so both the instance switch and foreground policy
		// are checked again after it returns; execution admission and
		// CheckExtensionCall share this exact check.
		check := func(ctx context.Context) error {
			if !e.extensionExecutionAllowed(ctx, name) {
				return toolruntime.ErrUnavailable
			}
			if err := grant(ctx); err != nil {
				return err
			}
			if !e.extensionExecutionAllowed(ctx, name) {
				return toolruntime.ErrUnavailable
			}
			return nil
		}
		// An optional adapter visibility filter is wrapped with the host
		// foreground policy. Without one, the registration keeps the existing
		// availability behavior in the request snapshot.
		var modelVisible func(context.Context) bool
		if registration.ModelVisible != nil {
			visible := registration.ModelVisible
			modelVisible = func(ctx context.Context) bool {
				if _, ok := e.resolveForegroundExtension(ctx); !ok {
					return false
				}
				return visible(ctx)
			}
		}
		wrapped[index] = toolruntime.ExtensionRegistration{
			Tool:         registration.Tool,
			Check:        check,
			ModelVisible: modelVisible,
		}
	}
	return e.toolRegistry.PrepareExtension(owner, wrapped...)
}

func (e *Engine) extensionExecutionAllowed(ctx context.Context, name string) bool {
	if !e.ToolEnabled(name) {
		return false
	}
	_, ok := e.resolveForegroundExtension(ctx)
	return ok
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
