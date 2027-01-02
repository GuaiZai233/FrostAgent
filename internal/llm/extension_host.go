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

// ReservedExtensionHostTool also protects inactive tools in agent-free runtimes.
func ReservedExtensionHostTool(name string) bool {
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

// Prepare stages one extension generation through the host-admitted registry,
// which applies the engine's unified foreground, switch and revalidation
// policy to both this seam and raw registry registrations. The group is
// invisible until Publish validates the whole competing-name set atomically.
func (h *ExtensionHost) Prepare(owner toolruntime.ExtensionOwner, registrations ...toolruntime.ExtensionRegistration) (*toolruntime.PluginGroup, error) {
	e := h.engine
	if e == nil || e.toolRegistry == nil || e.InstanceID == "" || owner.Instance == "" || owner.Instance != e.InstanceID || len(registrations) == 0 {
		return nil, toolruntime.ErrInvalid
	}
	return e.toolRegistry.PrepareExtension(owner, registrations...)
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
	run, ok := ForegroundToolRun(ctx, e.InstanceID)
	if !ok || e.subagentEpochStale(run) {
		return RunContext{}, false
	}
	return run, true
}

// ForegroundToolRun checks the trusted Go tool context, not a plugin payload.
// The request owner must separately check the live epoch and tool grants.
func ForegroundToolRun(ctx context.Context, instance string) (RunContext, bool) {
	run, ok := RunContextFromContext(ctx)
	child, _ := ctx.Value(subagentCatalogKey{}).(bool)
	if !ok || child || run.Mock || run.Proactive || run.TempChat != nil || instance == "" || run.InstanceID != instance || runCanceled(ctx) {
		return RunContext{}, false
	}
	return run, true
}
