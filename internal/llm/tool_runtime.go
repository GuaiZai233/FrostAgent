package llm

import (
	"context"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

type subagentCatalogKey struct{}

// RegisterBuiltin is the host assembly seam. A production registration never
// acquires pending effects by returning text that resembles a message.
func (e *Engine) RegisterBuiltin(r *toolruntime.Registry, tool ToolExecutor, subagentOnly bool) (toolruntime.Handle, error) {
	return e.registerGoTool(r, tool, subagentOnly, false)
}

func (e *Engine) registerGoTool(r *toolruntime.Registry, tool ToolExecutor, subagentOnly, legacy bool) (toolruntime.Handle, error) {
	return r.Register(goRegistration(tool, subagentOnly, legacy, func(_ context.Context, name string) bool {
		return e.ToolEnabled(name) && (!stickerTool(name) || e.policyProvider().legacy != nil)
	}))
}

// PrepareNativeTools shares the Go executor and turn restrictions with static
// tools. The instance supplies its own live request and switch checks.
func PrepareNativeTools(registry *toolruntime.Registry, id string, generation uint64, allow toolruntime.Policy, tools ...ToolExecutor) (*toolruntime.PluginGroup, error) {
	if registry == nil || allow == nil {
		return nil, toolruntime.ErrInvalid
	}
	owner := toolruntime.Owner{Source: toolruntime.Builtin, ID: id, Generation: generation}
	regs := make([]toolruntime.Registration, len(tools))
	for i, tool := range tools {
		if stickerTool(tool.Name()) {
			return nil, toolruntime.ErrInvalid // Requires the dedicated sticker policy binding.
		}
		regs[i] = goRegistration(tool, false, false, allow)
		regs[i].Owner = owner
	}
	return registry.PrepareBuiltin(regs...)
}

func goRegistration(tool ToolExecutor, subagentOnly, legacy bool, allow toolruntime.Policy) toolruntime.Registration {
	name := tool.Name()
	params := tool.Parameters()
	// Historical llm.ToolExecutor fixtures can omit a parameterless schema.
	if legacy && len(params) == 0 {
		params = map[string]any{"type": "object"}
	}
	return toolruntime.Registration{
		Owner: toolruntime.Owner{Source: toolruntime.Builtin, ID: "host", Generation: 1},
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Description: tool.Description(), Parameters: params},
			Execute: func(ctx context.Context, input core.ToolCall) (core.ToolExecutionResult, error) {
				call := ToolCall{ID: input.ID, Type: input.Type, Function: ToolCallFunction(input.Function)}
				// Only the original host facade's memory/message fixtures depend on
				// text inference. Neither generic registrations nor MCP opt in.
				legacyEffects := legacy && (name == "memory" || name == "send_message" || name == "send_sticker")
				return executeGoTool(ctx, tool, call, legacyEffects)
			},
		},
		Check: func(ctx context.Context) error {
			subagent, _ := ctx.Value(subagentCatalogKey{}).(bool)
			if (subagentOnly && !subagent) || !allow(ctx, name) {
				return toolruntime.ErrUnavailable
			}
			run, _ := RunContextFromContext(ctx)
			if !subagent && run.Proactive && !IsProactiveAllowedTool(name) {
				opt, ok := tool.(interface{ IsProactiveAllowed() bool })
				if name == "send_sticker" || !ok || !opt.IsProactiveAllowed() {
					return toolruntime.ErrUnavailable
				}
			}
			if a, ok := tool.(interface{ IsEnabledForContext(context.Context) bool }); ok {
				if !a.IsEnabledForContext(ctx) {
					if reason, ok := tool.(interface{ UnavailableReason(context.Context) error }); ok {
						if err := reason.UnavailableReason(ctx); err != nil {
							return err
						}
					}
					return toolruntime.ErrUnavailable
				}
			} else if a, ok := tool.(interface{ IsEnabled() bool }); ok && !a.IsEnabled() {
				return toolruntime.ErrUnavailable
			}
			return nil
		},
	}
}

// Each catalog carries a private request context through the archive worker
// and delivery hook. The provider only receives detached definitions.
type toolRequest struct {
	ctx      context.Context
	snapshot *toolruntime.Snapshot
}

func (e *Engine) validToolRun(ctx context.Context, run RunContext) bool {
	current, _ := RunContextFromContext(ctx)
	return current.authority == run.authority && !runCanceled(ctx) && !e.subagentEpochStale(run)
}

func (e *Engine) dialogueTools(ctx context.Context, r *toolruntime.Registry) (toolRequest, []core.Tool) {
	run, _ := RunContextFromContext(ctx)
	ctx = context.WithValue(ctx, subagentCatalogKey{}, false)
	var snapshot *toolruntime.Snapshot
	for {
		provider := e.policyProvider()
		requestCtx, current := r.Snapshot(ctx, func(ctx context.Context, name string) bool {
			if !e.validToolRun(ctx, run) || tempChatToolBlocked(name, run.TempChat) {
				return false
			}
			if stickerTool(name) && (provider != e.policyProvider() || provider.decide == nil || !e.ToolEnabled(name)) {
				return false
			}
			if run.Proactive && (strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "plugin__")) {
				return false
			}
			// Ordinary extensions have unprefixed shared names. Host foreground
			// and instance policy is enforced by the registry admission policy
			// for both entry points; this guards the actual model catalog path as
			// well while leaving explicitly visible tools independent of the
			// execution switch.
			if r.HasExtension(name) {
				if run.Proactive || run.Mock || run.TempChat != nil || run.InstanceID != e.InstanceID {
					return false
				}
			} else if run.dialogue != nil && !e.ToolEnabled(name) {
				// The shared registry was not built by this engine. Its owner's
				// policy cannot replace the instance's execution switch.
				return false
			}
			if name != SubagentToolName {
				return true
			}
			if run.SubagentCompletion == nil {
				return false
			}
			_, _, err := e.resolveSubagentTarget(ctx, run)
			return err == nil
		})
		if provider == e.policyProvider() || ctx.Err() != nil {
			ctx, snapshot = requestCtx, current
			break
		}
	}
	tools := snapshot.Tools()
	if run.Proactive {
		for i := range tools {
			if tools[i].Name != "send_message" {
				continue
			}
			if run.Awareness {
				tools[i].Description = "Send text and native mentions to the current conversation. No triggering message exists. Only known current-group member IDs may be mentioned; session changes, quotes, media and files are unavailable."
				tools[i].Parameters = proactive.AwarenessParameters()
			} else {
				tools[i].Description = proactive.SpecificReplyDescription
				tools[i].Parameters = proactive.SpecificReplyParameters()
			}
		}
	}
	return toolRequest{context.WithValue(ctx, turnToolCatalogKey{}, snapshot), snapshot}, tools
}

func (e *Engine) childTools(ctx context.Context, r *toolruntime.Registry, names []string, sandboxReady bool) (toolRequest, []core.Tool) {
	run, _ := RunContextFromContext(ctx)
	names = slices.Clone(names)
	ctx = context.WithValue(ctx, subagentCatalogKey{}, true)
	ctx, snapshot := r.Snapshot(ctx, func(ctx context.Context, name string) bool {
		if r.HasExtension(name) {
			return false
		}
		return slices.Contains(names, name) && (!sandboxToolNames[name] || sandboxReady) && !tempChatToolBlocked(name, run.TempChat) && e.validToolRun(ctx, run)
	})
	// Keep the profile's order and deduplicate repeated grants.
	tools := snapshot.Tools()
	e.applyToolGuidance(tools, nil)
	slices.SortFunc(tools, func(a, b core.Tool) int { return slices.Index(names, a.Name) - slices.Index(names, b.Name) })
	return toolRequest{context.WithValue(ctx, turnToolCatalogKey{}, snapshot), snapshot}, tools
}

func (q toolRequest) bind(call ToolCall) (*toolruntime.Invocation, bool) {
	return q.snapshot.Bind(core.ToolCall{ID: call.ID, Type: call.Type, Function: core.ToolCallFunction(call.Function)})
}

// ToolInstallBackup captures the tool-facing state of an engine so a failed
// construction can drop every staged registration and restore prior owners.
type ToolInstallBackup struct {
	toolRegistry      *toolruntime.Registry
	toolRegistryMap   map[string]ToolExecutor
	subagentRegistry  map[string]ToolExecutor
	native            []toolruntime.Handle
	originals         []ToolExecutor
	describeCompanion func(string) string
	mcpDirectory      *mcp.Directory
}

func (e *Engine) BackupTools() ToolInstallBackup {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	return ToolInstallBackup{
		toolRegistry: e.toolRegistry, toolRegistryMap: e.ToolRegistry, subagentRegistry: e.SubagentTools,
		native: e.policy.native, originals: e.policy.originals, describeCompanion: e.policy.describeCompanion,
		mcpDirectory: e.mcpDirectory,
	}
}

func (e *Engine) RestoreTools(backup ToolInstallBackup) {
	e.policy.mu.Lock()
	e.policy.native, e.policy.originals = backup.native, backup.originals
	e.policy.describeCompanion = backup.describeCompanion
	e.policy.mu.Unlock()
	e.ToolRegistry, e.SubagentTools = backup.toolRegistryMap, backup.subagentRegistry
	e.toolRegistry = backup.toolRegistry
	e.mcpDirectory = backup.mcpDirectory
}

func (e *Engine) configureToolRegistry(r *toolruntime.Registry) error {
	if e.InstanceID != "" {
		if err := r.BindInstance(e.InstanceID); err != nil {
			return err
		}
	}
	r.SetExtensionHostPolicy(ReservedExtensionHostTool)
	r.SetExtensionAccessPolicy(toolruntime.ExtensionAccessPolicy{
		Foreground: func(ctx context.Context) bool {
			_, ok := e.resolveForegroundExtension(ctx)
			return ok
		},
		Execute: func(ctx context.Context, name string) bool {
			return e.extensionExecutionAllowed(ctx, name)
		},
	})
	return nil
}

// InstallTools runs once during construction, before publication. Build both
// management projections only after every registration has succeeded.
func (e *Engine) InstallTools(builtins, child []ToolExecutor) error {
	return e.InstallToolsInto(new(toolruntime.Registry), builtins, child)
}

// InstallToolsInto uses the private candidate's fresh registry. A failed
// installation discards the candidate; no partial registrations go live.
func (e *Engine) InstallToolsInto(r *toolruntime.Registry, builtins, child []ToolExecutor) error {
	if err := e.configureToolRegistry(r); err != nil {
		return err
	}
	mainTools, childTools := make(map[string]ToolExecutor), make(map[string]ToolExecutor)
	var native []toolruntime.Handle
	var originals []ToolExecutor
	for _, tool := range builtins {
		h, err := e.RegisterBuiltin(r, tool, false)
		if err != nil {
			return err
		}
		if stickerTool(tool.Name()) {
			native = append(native, h)
			originals = append(originals, tool)
		}
		mainTools[tool.Name()] = tool
	}
	for _, tool := range child {
		if _, err := e.RegisterBuiltin(r, tool, true); err != nil {
			return err
		}
		childTools[tool.Name()] = tool
	}
	e.policy.native, e.policy.originals = native, originals
	if tool, ok := mainTools["send_message"].(interface{ DescriptionWithPolicy(string) string }); ok {
		e.policy.describeCompanion = tool.DescriptionWithPolicy
	}
	e.ToolRegistry, e.SubagentTools = mainTools, childTools
	e.toolRegistry = r
	if e.MCPManager != nil {
		e.mcpDirectory = mcp.NewDirectory(e.MCPManager, r)
	}
	return nil
}

// builtinRegistry imports maps only for manually constructed legacy engines.
// An installed but empty registry is authoritative, including after disposal.
func (e *Engine) builtinRegistry(child bool) *toolruntime.Registry {
	r := e.toolRegistry
	if r == nil {
		r = new(toolruntime.Registry)
		if err := e.configureToolRegistry(r); err != nil {
			e.Log().Warn(logs.TOOL, err.Error())
		}
		for name, tool := range e.ToolRegistry {
			// Legacy child maps could override a shared tool for this profile.
			if child && e.SubagentTools[name] != nil {
				continue
			}
			if _, err := e.registerGoTool(r, tool, false, true); err != nil {
				e.Log().Warn(logs.TOOL, err.Error())
			}
		}
		if child {
			for _, tool := range e.SubagentTools {
				if _, err := e.registerGoTool(r, tool, true, true); err != nil {
					e.Log().Warn(logs.TOOL, err.Error())
				}
			}
		}
	}
	return r
}

func (e *Engine) requestRegistry() *toolruntime.Registry { return e.registryFor(false) }

func (e *Engine) registryFor(child bool) *toolruntime.Registry {
	r, d := e.builtinRegistry(child), e.mcpDirectory
	if e.toolRegistry == nil && e.MCPManager != nil {
		d = mcp.NewDirectory(e.MCPManager, r)
	}
	if d != nil {
		if err := d.Refresh(); err != nil {
			e.Log().Warn(logs.TOOL, err.Error())
		}
	}
	return r
}
