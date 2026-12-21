package toolruntime

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// Extension is the ordinary shared tool source for host-controlled Go and
// trusted TS adapters. Legacy plugin__ artifacts keep using Plugin.
const Extension Source = "extension"

// ExtensionOwner identifies one instance generation of an ordinary extension.
// Instance is checked by the host adapter and carried separately from the
// public registration owner so an entry can never move between instances.
type ExtensionOwner struct {
	Instance   string
	ID         string
	Generation uint64
}

// ExtensionRegistration is one shared-namespace tool supplied by an ordinary
// extension adapter. Check verifies the adapter's live grant or scope.
type ExtensionRegistration struct {
	Tool  core.ToolBinding
	Check Check
}

// ExtensionName is the shared model-visible name shape for ordinary
// extensions. It intentionally excludes the legacy plugin__ and MCP
// namespaces and every host-reserved tool name.
var extensionName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// reservedHostTools includes host capabilities that may be temporarily
// unregistered or represented only by an internal marker. Reserving the full
// host surface prevents an extension from later shadowing one of them.
var reservedHostTools = map[string]struct{}{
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

// ReservedHostTool reports whether name belongs to the host or a reserved
// namespace and therefore cannot be used by an ordinary extension.
func ReservedHostTool(name string) bool {
	if _, ok := reservedHostTools[name]; ok {
		return true
	}
	return strings.HasPrefix(name, "actionscat_")
}

func validExtensionName(name string) bool {
	return extensionName.MatchString(name) && !ReservedHostTool(name) &&
		!strings.HasPrefix(name, "mcp__") && !strings.HasPrefix(name, "plugin__")
}

func validExtensionIdentity(value string) bool {
	if value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return false
	}
	return strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

// PrepareExtension stages an ordinary extension generation in the shared
// visible namespace. No entry is registered until Publish succeeds for the
// whole group. Callers must use the host adapter that wraps Check with instance
// and runtime authorization; this method enforces identity and names only.
func (r *Registry) PrepareExtension(owner ExtensionOwner, registrations ...ExtensionRegistration) (*PluginGroup, error) {
	if len(registrations) == 0 || !validExtensionIdentity(owner.Instance) || !validExtensionIdentity(owner.ID) || owner.Generation == 0 {
		return nil, ErrInvalid
	}
	internal := Owner{Source: Extension, ID: owner.ID, Generation: owner.Generation}
	entries := make([]*entry, 0, len(registrations))
	names := make(map[string]struct{}, len(registrations))
	for _, reg := range registrations {
		e, err := prepare(Registration{Owner: internal, Tool: reg.Tool, Check: reg.Check})
		if err != nil {
			return nil, err
		}
		if _, exists := names[e.name]; exists {
			return nil, fmt.Errorf("%w: duplicate extension tool %s", ErrConflict, e.name)
		}
		e.instance = owner.Instance
		names[e.name] = struct{}{}
		entries = append(entries, e)
	}
	return r.reservePlugin(entries...), nil
}

// HasExtension reports whether a live ordinary extension tool currently owns
// the exact visible name.
func (r *Registry) HasExtension(name string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.entries[name]
	return e != nil && e.owner.Source == Extension
}

// RegisteredTool is public read-only registration metadata for management.
type RegisteredTool struct {
	Name        string
	Description string
	Source      Source
}

// RegisteredTools returns read-only metadata for the requested source,
// without checks, executors or grants. Only management projections use this.
func (r *Registry) RegisteredTools(source Source) []RegisteredTool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	tools := make([]RegisteredTool, 0, len(r.entries))
	for _, e := range r.entries {
		if e.owner.Source == source {
			tools = append(tools, RegisteredTool{Name: e.name, Description: e.description, Source: e.owner.Source})
		}
	}
	r.mu.RUnlock()
	slices.SortFunc(tools, func(a, b RegisteredTool) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return tools
}
