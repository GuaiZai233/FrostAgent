package llm

import (
	"encoding/json"

	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const DisabledToolsKey = "DISABLED_TOOLS"

// ManagedTool is a console projection, not a model definition or execution grant.
// Available reports provider prerequisites independently of the instance switch.
type ManagedTool struct {
	Name, Description       string
	Available, SubagentOnly bool
}

// ManagedTools lists each switch once, preferring dialogue tools on name clashes.
func (e *Engine) ManagedTools() []ManagedTool {
	e.policy.mu.Lock()
	p := e.policyProvider()
	// The sticker host publishes both aliases under one full-instance grant.
	// A model snapshot would require a real session and conflate the switch
	// with availability. Check the published generation without invoking it.
	plugin := p.handle.ID() != 0 && e.toolRegistry.HasStickerSender(p.handle)
	e.policy.mu.Unlock()
	var guidance string
	if plugin && e.ToolEnabled(p.tool) {
		guidance = p.guidance
	}
	entries := make([]ManagedTool, 0, len(e.ToolRegistry)+len(e.SubagentTools))
	seen := make(map[string]bool, len(e.ToolRegistry)+len(e.SubagentTools))
	add := func(t ToolExecutor, child bool) {
		entry := ManagedTool{Name: t.Name(), Description: t.Description(), Available: true, SubagentOnly: child}
		if p.legacy == nil && stickerTool(entry.Name) {
			entry.Available = plugin
			if !plugin {
				entry.Description = "表情包提供方不可用。"
			} else if entry.Name == p.tool {
				entry.Description = "从表情包库搜索并发送表情包。" + guidance
			}
		} else if a, ok := t.(interface{ IsEnabled() bool }); ok {
			entry.Available = a.IsEnabled()
		}
		if p.legacy == nil && entry.Name == "send_message" && !child {
			entry.Description = e.companionDescription(entry.Description, guidance)
		}
		seen[entry.Name] = true
		entries = append(entries, entry)
	}
	for _, tool := range e.ToolRegistry {
		add(tool, false)
	}
	for name, tool := range e.SubagentTools {
		if _, shadowed := e.ToolRegistry[name]; !shadowed {
			add(tool, true)
		}
	}
	// Ordinary extension tools are dynamic host registrations, not legacy map
	// entries. Their management availability is independent of DISABLED_TOOLS.
	for _, tool := range e.toolRegistry.RegisteredTools(toolruntime.Extension) {
		if seen[tool.Name] {
			continue
		}
		entries = append(entries, ManagedTool{Name: tool.Name, Description: tool.Description, Available: true})
	}
	return entries
}

// HasManagedTool reports whether name is a console-manageable registered tool,
// including dynamically published ordinary extension tools.
func (e *Engine) HasManagedTool(name string) bool {
	if e == nil {
		return false
	}
	if _, ok := e.ToolRegistry[name]; ok {
		return true
	}
	if _, ok := e.SubagentTools[name]; ok {
		return true
	}
	return e.toolRegistry != nil && e.toolRegistry.HasExtension(name)
}

// ToolEnabled is the instance-level switch, independent of prerequisite checks.
func (e *Engine) ToolEnabled(name string) bool {
	return e == nil || ToolEnabledForScope(e.Scope, name)
}

// ToolEnabledForScope applies the same live switch to routed capabilities
// whose legacy settings are not standalone registry entries.
func ToolEnabledForScope(scope *runtimescope.Scope, name string) bool {
	if scope == nil || scope.Config == nil {
		return true
	}
	raw := scope.Config.Get(DisabledToolsKey)
	if raw == "" {
		return true
	}
	var disabled []string
	if json.Unmarshal([]byte(raw), &disabled) != nil {
		return false
	}
	for _, item := range disabled {
		if item == name || name == qqextend.ToolName && item == "qq" {
			return false
		}
	}
	return true
}
