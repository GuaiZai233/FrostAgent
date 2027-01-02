// Package toolruntime owns model tool registrations for one host runtime.
package toolruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/google/jsonschema-go/jsonschema"
)

type Source string

const (
	Builtin Source = "builtin"
	MCP     Source = "mcp"
	Plugin  Source = "plugin"
)

// Owner is supplied by the host adapter, never by a model or remote result.
type Owner struct {
	Source     Source
	ID         string
	Generation uint64
}

// Check must verify live owner/dependency state and host authorization. It
// is called without a registry lock and may run concurrently on different Runs.
type Check func(context.Context) error

type Registration struct {
	Owner Owner
	Tool  core.ToolBinding
	Check Check
}

var (
	ErrConflict  = errors.New("tool name already registered")
	ErrInvalid   = errors.New("invalid tool registration")
	toolName     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	externalName = regexp.MustCompile(`^(mcp|plugin)__[A-Za-z0-9_]+__[A-Za-z0-9_]+$`)
)

// A registration is immutable after publication. Store the wire schema rather
// than any caller-owned maps, slices or custom JSON marshalers.
type entry struct {
	id                uint64
	owner             Owner
	instance          string // ordinary extension instance; empty for legacy entries
	name, description string
	schema            []byte
	execute           core.ToolExecutor
	check             Check
	modelVisible      func(context.Context) bool // optional independent catalog filter
	catalogVisible    bool                       // visibility captured in an atomic discovery batch
}

type Registry struct {
	mu              sync.RWMutex
	nextID          uint64
	replacements    uint64 // retry discovery across group replacement or disposal
	instance        string // host instance bound by the assembly
	hostReserved    func(string) bool
	extensionAccess ExtensionAccessPolicy
	bindRequest     func(context.Context) Policy
	entries         map[string]*entry
}

// NewRegistryWithRequestPolicy binds a mandatory policy once per snapshot,
// before discovery. It is independent of any narrower caller-supplied policy.
func NewRegistryWithRequestPolicy(bind func(context.Context) Policy) *Registry {
	return &Registry{bindRequest: bind}
}

// Handle is scoped to its registry and a single registration, not a name.
type Handle struct {
	registry *Registry
	name     string
	id       uint64
}

func (h Handle) ID() uint64 { return h.id }

func (h Handle) Dispose() {
	r := h.registry
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disposeLocked(h)
}

func (r *Registry) disposeLocked(h Handle) {
	if current := r.entries[h.name]; h.registry == r && current != nil && current.id == h.id {
		delete(r.entries, h.name)
	}
}

func prepare(reg Registration) (*entry, error) {
	d := reg.Tool.Definition
	if reg.Tool.Execute == nil || reg.Check == nil || !validName(reg.Owner, d.Name) || !utf8.ValidString(d.Description) || len(d.Description) > 64<<10 {
		return nil, fmt.Errorf("%w: owner, name, description, executor or policy", ErrInvalid)
	}
	schema, err := json.Marshal(d.Parameters)
	if err != nil || len(schema) > 256<<10 {
		return nil, fmt.Errorf("%w: invalid or oversized schema for %s", ErrInvalid, d.Name)
	}
	var parsed jsonschema.Schema
	if json.Unmarshal(schema, &parsed) != nil || parsed.Type != "object" || !validTypes(&parsed, 0) {
		return nil, fmt.Errorf("%w: expected object schema for %s", ErrInvalid, d.Name)
	}
	// Never load external references from an untrusted tool definition.
	if _, err := parsed.Resolve(nil); err != nil {
		return nil, fmt.Errorf("%w: invalid schema for %s: %v", ErrInvalid, d.Name, err)
	}
	return &entry{owner: reg.Owner, name: d.Name, description: d.Description, schema: schema, execute: reg.Tool.Execute, check: reg.Check}, nil
}

func (r *Registry) Register(reg Registration) (Handle, error) {
	// Ordinary extensions are always staged as one generation group so a
	// failed candidate cannot leave a half-published visible registration.
	if reg.Owner.Source == Extension {
		return Handle{}, fmt.Errorf("%w: extension owner requires PrepareExtension", ErrInvalid)
	}
	e, err := prepare(reg)
	if err != nil {
		return Handle{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerLocked(e)
}

func (r *Registry) registerLocked(e *entry) (Handle, error) {
	if r.entries[e.name] != nil {
		return Handle{}, fmt.Errorf("%w: %s", ErrConflict, e.name)
	}
	if r.entries == nil {
		r.entries = make(map[string]*entry)
	}
	r.nextID++
	e.id = r.nextID
	r.entries[e.name] = e
	return Handle{registry: r, name: e.name, id: e.id}, nil
}

// PublishMCP applies one already-filtered host discovery delta atomically.
// Invalid or conflicting definitions are absent from the returned successes.
// Schema parsing and any custom marshaling happen before the registry lock.
func (r *Registry) PublishMCP(retire []Handle, add []Registration) map[string]Handle {
	prepared := make([]*entry, 0, len(add))
	for _, reg := range add {
		if reg.Owner.Source != MCP {
			continue
		}
		e, err := prepare(reg)
		if err != nil {
			continue
		}
		e.catalogVisible = true
		prepared = append(prepared, e)
	}
	published := make(map[string]Handle, len(prepared))
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range retire {
		if e := r.entries[h.name]; e != nil && e.catalogVisible {
			r.disposeLocked(h)
		}
	}
	for _, e := range prepared {
		if h, err := r.registerLocked(e); err == nil {
			published[e.name] = h
		}
	}
	return published
}

// Resolve checks references and patterns but accepts unknown type names.
// Visit only schema positions, never literals such as enum values or examples.
func validTypes(s *jsonschema.Schema, depth int) bool {
	if s == nil {
		return true
	}
	if depth > 64 {
		return false
	}
	types := s.Types
	if s.Type != "" {
		types = []string{s.Type}
	}
	if types != nil && len(types) == 0 {
		return false
	}
	seen := make(map[string]bool)
	for _, typ := range types {
		switch typ {
		case "null", "boolean", "object", "array", "number", "integer", "string":
			if seen[typ] {
				return false
			}
			seen[typ] = true
		default:
			return false
		}
	}
	for _, m := range []map[string]*jsonschema.Schema{s.Defs, s.Definitions, s.DependencySchemas, s.DependentSchemas, s.Properties, s.PatternProperties} {
		for _, child := range m {
			if !validTypes(child, depth+1) {
				return false
			}
		}
	}
	for _, list := range [][]*jsonschema.Schema{s.AllOf, s.AnyOf, s.OneOf, s.PrefixItems, s.ItemsArray,
		{s.Items, s.AdditionalItems, s.Contains, s.UnevaluatedItems, s.AdditionalProperties, s.PropertyNames, s.UnevaluatedProperties, s.Not, s.If, s.Then, s.Else, s.ContentSchema}} {
		for _, child := range list {
			if !validTypes(child, depth+1) {
				return false
			}
		}
	}
	return true
}

func validName(owner Owner, name string) bool {
	if owner.Generation == 0 || strings.TrimSpace(owner.ID) == "" || !toolName.MatchString(name) {
		return false
	}
	switch owner.Source {
	case Builtin:
		return !strings.HasPrefix(name, "mcp__") && !strings.HasPrefix(name, "plugin__")
	case MCP:
		// The MCP adapter is authoritative for sanitized and hashed names.
		return strings.HasPrefix(name, "mcp__") && externalName.MatchString(name)
	case Plugin:
		return !strings.Contains(owner.ID, "__") && !strings.HasSuffix(owner.ID, "_") &&
			strings.HasPrefix(name, "plugin__"+owner.ID+"__") && externalName.MatchString(name)
	case Extension:
		return validExtensionName(name) && validExtensionIdentity(owner.ID)
	default:
		return false
	}
}
