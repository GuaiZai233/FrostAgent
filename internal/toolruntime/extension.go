package toolruntime

import (
	"context"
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
// ModelVisible is an optional independent model catalog filter; nil applies no
// additional visibility filter. When provided it decides catalog discovery
// without consulting Check, so hiding or showing a tool is independent of
// execution authorization and the instance switch.
type ExtensionRegistration struct {
	Tool         core.ToolBinding
	Check        Check
	ModelVisible func(context.Context) bool
}

// ExtensionAccessPolicy is the host assembly's admission policy applied to
// every ordinary extension registration, whether prepared through the high
// level ExtensionHost seam or a raw registry handle. Foreground gates explicit
// model visibility and Execute gates execution admission, revalidated before
// and after the adapter grant. Policies are host-owned callbacks; the generic
// layer adds no business names or instance assumptions.
type ExtensionAccessPolicy struct {
	Foreground func(context.Context) bool
	Execute    func(context.Context, string) bool
}

// extensionName is the shared model-visible name shape for ordinary
// extensions. It intentionally excludes the legacy plugin__ and MCP
// namespaces. Host-owned reserved names are supplied by the host assembly
// through SetExtensionHostPolicy.
var extensionName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func validExtensionName(name string) bool {
	return extensionName.MatchString(name) &&
		!strings.HasPrefix(name, "mcp__") && !strings.HasPrefix(name, "plugin__")
}

func validExtensionIdentity(value string) bool {
	if value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return false
	}
	return strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

// BindInstance pins this registry to the host instance. Raw registry handles
// exposed by a host must not accept ordinary extension owners from another
// instance. The first non-empty binding wins; rebinding to another instance is
// rejected.
func (r *Registry) BindInstance(instance string) error {
	if !validExtensionIdentity(instance) {
		return ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.instance != "" && r.instance != instance {
		return ErrConflict
	}
	r.instance = instance
	return nil
}

// SetExtensionHostPolicy installs the host assembly's reserved extension tool
// policy. The predicate returns true when a name belongs to the host (including
// host capabilities that are not currently activated) and must not be used by
// an ordinary extension. Reserved names are monotonic: a later policy can add
// reservations but never clears or narrows existing protection, and nil is
// ignored once a policy is installed or when no policy is being supplied.
func (r *Registry) SetExtensionHostPolicy(reserved func(name string) bool) {
	if reserved == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if previous := r.hostReserved; previous != nil {
		r.hostReserved = func(name string) bool {
			return previous(name) || reserved(name)
		}
		return
	}
	r.hostReserved = reserved
}

// SetExtensionAccessPolicy installs the host assembly's admission policy for
// ordinary extension registrations. Policies are monotonic and restrictive:
// a later component can add a restriction but nil never clears existing host
// gates.
func (r *Registry) SetExtensionAccessPolicy(policy ExtensionAccessPolicy) {
	if policy.Foreground == nil && policy.Execute == nil {
		return
	}
	// A foreground-only policy also gates default execution checks. Resolve
	// that derived Execute gate at install time so later additions merge with
	// the same restriction regardless of the order policies are supplied.
	if policy.Execute == nil && policy.Foreground != nil {
		foreground := policy.Foreground
		policy.Execute = func(ctx context.Context, _ string) bool { return foreground(ctx) }
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	previous := r.extensionAccess
	if previous.Foreground != nil && policy.Foreground != nil {
		oldForeground, nextForeground := previous.Foreground, policy.Foreground
		policy.Foreground = func(ctx context.Context) bool { return oldForeground(ctx) && nextForeground(ctx) }
	} else if policy.Foreground == nil {
		policy.Foreground = previous.Foreground
	}
	if previous.Execute != nil && policy.Execute != nil {
		oldExecute, nextExecute := previous.Execute, policy.Execute
		policy.Execute = func(ctx context.Context, name string) bool { return oldExecute(ctx, name) && nextExecute(ctx, name) }
	} else if policy.Execute == nil {
		policy.Execute = previous.Execute
	}
	r.extensionAccess = policy
}

// PrepareExtension stages an ordinary extension generation in the shared
// visible namespace. No entry is registered until Publish succeeds for the
// whole group. Callers must use the host adapter that wraps Check with instance
// and runtime authorization; this method enforces identity, binding and names.
func (r *Registry) PrepareExtension(owner ExtensionOwner, registrations ...ExtensionRegistration) (*PluginGroup, error) {
	if len(registrations) == 0 || !validExtensionIdentity(owner.Instance) || !validExtensionIdentity(owner.ID) || owner.Generation == 0 {
		return nil, ErrInvalid
	}
	r.mu.RLock()
	bound, reserved, access := r.instance, r.hostReserved, r.extensionAccess
	r.mu.RUnlock()
	if bound != "" && owner.Instance != bound {
		return nil, ErrInvalid
	}
	authorize := access.Execute
	if authorize == nil && access.Foreground != nil {
		foreground := access.Foreground
		authorize = func(ctx context.Context, _ string) bool { return foreground(ctx) }
	}
	internal := Owner{Source: Extension, ID: owner.ID, Generation: owner.Generation}
	entries := make([]*entry, 0, len(registrations))
	names := make(map[string]struct{}, len(registrations))
	for _, reg := range registrations {
		name := reg.Tool.Definition.Name
		if reserved != nil && reserved(name) {
			return nil, fmt.Errorf("%w: host-reserved extension tool %s", ErrInvalid, name)
		}
		if reg.Check == nil {
			return nil, fmt.Errorf("%w: extension tool %s missing check", ErrInvalid, name)
		}
		check := reg.Check
		if authorize != nil {
			grant := check
			allow := authorize
			check = func(ctx context.Context) error {
				if !allow(ctx, name) {
					return ErrUnavailable
				}
				if err := grant(ctx); err != nil {
					return err
				}
				if !allow(ctx, name) {
					return ErrUnavailable
				}
				return nil
			}
		}
		visible := reg.ModelVisible
		if visible != nil && access.Foreground != nil {
			filter, foreground := visible, access.Foreground
			visible = func(ctx context.Context) bool { return foreground(ctx) && filter(ctx) }
		}
		e, err := prepare(Registration{Owner: internal, Tool: reg.Tool, Check: check})
		if err != nil {
			return nil, err
		}
		if _, exists := names[e.name]; exists {
			return nil, fmt.Errorf("%w: duplicate extension tool %s", ErrConflict, e.name)
		}
		e.instance = owner.Instance
		e.modelVisible = visible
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
