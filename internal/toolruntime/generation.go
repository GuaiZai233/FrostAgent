package toolruntime

import (
	"context"
	"fmt"
	"slices"
)

// PluginGroup reserves registration identities, not names or authority. A
// candidate is invisible until the entire group replaces the expected handles.
type PluginGroup struct {
	registry  *Registry
	entries   map[string]*entry
	published bool // guarded by registry.mu
}

// PluginName qualifies a local tool identically for native and hosted plugins.
// Only host-owned compatibility registrations may bypass this namespace.
func PluginName(id, local string) (string, error) {
	name := "plugin__" + id + "__" + local
	if !validName(Owner{Source: Plugin, ID: id, Generation: 1}, name) || local == "" || local[0] < 'a' || local[0] > 'z' {
		return "", ErrInvalid
	}
	return name, nil
}

// PrepareBuiltin stages a trusted native tool with its original public name.
// Guest registrations must always use PreparePlugin or the verified alias path.
func (r *Registry) PrepareBuiltin(reg Registration) (*PluginGroup, error) {
	if reg.Owner.Source != Builtin || reg.Owner.ID == "host" {
		return nil, ErrInvalid
	}
	e, err := prepare(reg)
	if err != nil {
		return nil, err
	}
	return r.reservePlugin(e), nil
}

func (r *Registry) PreparePlugin(registrations ...Registration) (*PluginGroup, error) {
	if len(registrations) == 0 {
		return nil, ErrInvalid
	}
	entries := make([]*entry, 0, len(registrations))
	names := make(map[string]struct{}, len(registrations))
	owner := registrations[0].Owner
	for _, reg := range registrations {
		if reg.Owner != owner || reg.Owner.Source != Plugin {
			return nil, ErrInvalid
		}
		e, err := prepare(reg)
		if err != nil {
			return nil, err
		}
		if _, exists := names[e.name]; exists {
			return nil, fmt.Errorf("%w: duplicate plugin tool %s", ErrConflict, e.name)
		}
		names[e.name] = struct{}{}
		entries = append(entries, e)
	}
	return r.reservePlugin(entries...), nil
}

// PrepareSticker is restricted to the same trusted host as RegisterStickerAlias.
// Do not relax the namespace rule for ordinary plugin registrations.
func (r *Registry) PrepareSticker(first, second Registration) (*PluginGroup, error) {
	if first.Owner != second.Owner || first.Tool.Definition.Name == second.Tool.Definition.Name {
		return nil, ErrInvalid
	}
	a, err := prepareStickerAlias(first)
	if err != nil {
		return nil, err
	}
	b, err := prepareStickerAlias(second)
	if err != nil {
		return nil, err
	}
	return r.reservePlugin(a, b), nil
}

func (r *Registry) reservePlugin(entries ...*entry) *PluginGroup {
	g := &PluginGroup{registry: r, entries: make(map[string]*entry, len(entries))}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range entries {
		r.nextID++
		e.id = r.nextID
		g.entries[e.name] = e
	}
	return g
}

func (g *PluginGroup) IsStickerGroup(r *Registry) bool {
	return g.registry == r && g.entries["send_sticker"] != nil && g.entries["steal_sticker"] != nil
}

func (g *PluginGroup) Handle(name string) Handle {
	if e := g.entries[name]; e != nil {
		return Handle{registry: g.registry, name: name, id: e.id}
	}
	return Handle{}
}

// Publish admits either a fresh group or an exact replacement. The host has
// already pinned both generations' commit gates. activate may only flip local
// admission bits and publish immutable pointers; no locks, callbacks or I/O.
func (g *PluginGroup) Publish(ctx context.Context, previous []Handle, activate func()) error {
	r := g.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if g.published {
		return ErrConflict
	}
	if g.isExtensionGroup() {
		return g.publishExtensionLocked(ctx, previous, activate)
	}
	if len(previous) != 0 && len(previous) != len(g.entries) {
		return ErrConflict
	}
	var owner Owner
	for name, next := range g.entries {
		old := r.entries[name]
		if len(previous) == 0 {
			if old != nil {
				return ErrConflict
			}
			continue
		}
		if old == nil || old.owner.Source != next.owner.Source || old.owner.ID != next.owner.ID || old.owner.Generation == next.owner.Generation || old.instance != next.instance || (owner != (Owner{}) && owner != old.owner) {
			return ErrConflict
		}
		owner = old.owner
		if !slices.Contains(previous, Handle{registry: r, name: name, id: old.id}) {
			return ErrConflict
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.entries == nil {
		r.entries = make(map[string]*entry)
	}
	for name, next := range g.entries {
		r.entries[name] = next
	}
	g.published = true
	if len(previous) != 0 {
		r.replacements++
	}
	if activate != nil {
		activate()
	}
	return nil
}

func (g *PluginGroup) isExtensionGroup() bool {
	for _, entry := range g.entries {
		return entry.owner.Source == Extension
	}
	return false
}

// publishExtensionLocked replaces the complete previous extension generation.
// The caller must pass every live handle of that generation: a partial handle
// set is rejected so old and new generations can never coexist. All validation
// happens before any registry mutation or activation.
func (g *PluginGroup) publishExtensionLocked(ctx context.Context, previous []Handle, activate func()) error {
	r := g.registry
	var nextOwner ExtensionOwner
	first := true
	for _, next := range g.entries {
		if next.owner.Source != Extension || next.owner.Generation == 0 || !validExtensionIdentity(next.instance) || !validExtensionIdentity(next.owner.ID) {
			return ErrConflict
		}
		owner := ExtensionOwner{Instance: next.instance, ID: next.owner.ID, Generation: next.owner.Generation}
		if first {
			nextOwner, first = owner, false
		} else if owner != nextOwner {
			return ErrConflict
		}
	}
	if r.instance != "" && nextOwner.Instance != r.instance {
		return ErrConflict
	}
	if len(previous) == 0 {
		for name := range g.entries {
			if r.entries[name] != nil {
				return ErrConflict
			}
		}
		// A new generation cannot coexist with another live generation of the
		// same extension instance without naming its exact previous handles.
		for _, entry := range r.entries {
			if entry.owner.Source == Extension && entry.owner.ID == nextOwner.ID && entry.instance == nextOwner.Instance {
				return ErrConflict
			}
		}
	} else {
		seen := make(map[Handle]struct{}, len(previous))
		var oldOwner Owner
		for _, handle := range previous {
			if handle.registry != r {
				return ErrConflict
			}
			if _, duplicate := seen[handle]; duplicate {
				return ErrConflict
			}
			old := r.entries[handle.name]
			if old == nil || old.id != handle.id || old.owner.Source != Extension ||
				old.owner.ID != nextOwner.ID || old.instance != nextOwner.Instance || old.owner.Generation == nextOwner.Generation {
				return ErrConflict
			}
			if oldOwner == (Owner{}) {
				oldOwner = old.owner
			} else if old.owner != oldOwner {
				return ErrConflict
			}
			seen[handle] = struct{}{}
		}
		// Every live member of the old generation must be present. This also
		// rejects stale, foreign and partial handle lists.
		for _, current := range r.entries {
			if current.owner.Source != Extension || current.owner.ID != nextOwner.ID || current.instance != nextOwner.Instance || current.owner.Generation == nextOwner.Generation {
				continue
			}
			if current.owner.Generation != oldOwner.Generation || current.owner != oldOwner {
				return ErrConflict
			}
			if _, ok := seen[Handle{registry: r, name: current.name, id: current.id}]; !ok {
				return ErrConflict
			}
		}
		for name := range g.entries {
			if old := r.entries[name]; old != nil {
				if old.owner.Source != Extension || old.owner.ID != nextOwner.ID || old.instance != nextOwner.Instance || old.owner.Generation == nextOwner.Generation || old.owner != oldOwner {
					return ErrConflict
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.entries == nil {
		r.entries = make(map[string]*entry)
	}
	for _, old := range previous {
		if current := r.entries[old.name]; current != nil && current.id == old.id {
			delete(r.entries, old.name)
		}
	}
	for name, next := range g.entries {
		r.entries[name] = next
	}
	g.published = true
	if len(previous) != 0 {
		r.replacements++
	}
	if activate != nil {
		activate()
	}
	return nil
}
