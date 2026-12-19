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
	if g.published || len(previous) != 0 && len(previous) != len(g.entries) {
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
		if old == nil || old.owner.Source != Plugin || old.owner.ID != next.owner.ID || old.owner.Generation == next.owner.Generation || (owner != (Owner{}) && owner != old.owner) {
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
