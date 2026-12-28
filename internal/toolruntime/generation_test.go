package toolruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestPreparePluginRejectsInvalidGroup(t *testing.T) {
	var registry Registry
	const read, write = "plugin__host__read", "plugin__host__write"
	a, b := fixture(read), fixture(write)
	a.Owner.Source, b.Owner.Source = Plugin, Plugin
	generation := b
	generation.Owner.Generation++
	foreign := b
	foreign.Owner.ID = "other"
	foreign.Tool.Definition.Name = "plugin__other__write"
	builtin := fixture("write")
	alias := aliasRegistration("send_sticker")
	for _, tc := range []struct {
		name string
		regs []Registration
		err  error
	}{
		{"empty", nil, ErrInvalid},
		{"duplicate", []Registration{a, a}, ErrConflict},
		{"mixed generation", []Registration{a, generation}, ErrInvalid},
		{"mixed owner", []Registration{a, foreign}, ErrInvalid},
		{"non-plugin", []Registration{builtin}, ErrInvalid},
		{"trusted alias", []Registration{alias}, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if g, err := registry.PreparePlugin(tc.regs...); g != nil || !errors.Is(err, tc.err) || registry.nextID != 0 {
				t.Fatalf("prepared invalid group: %v %v", g, err)
			}
		})
	}
	candidate, err := registry.PreparePlugin(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Register(b); err != nil {
		t.Fatal(err)
	}
	if err := candidate.Publish(t.Context(), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted partially conflicting group", err)
	}
	if _, snapshot := registry.Snapshot(t.Context(), nil); snapshot.Has(read) || !snapshot.Has(write) {
		t.Fatal("failed group changed registrations")
	}
}

func TestBuiltinGroupAdmissionAndRetirement(t *testing.T) {
	var registry Registry
	a, b := fixture("lookup"), fixture("read")
	a.Owner = Owner{Builtin, "fixture", 1}
	b.Owner = a.Owner
	foreign, later, invalid, reserved := b, b, b, b
	foreign.Owner.ID = "another"
	later.Owner.Generation++
	invalid.Tool.Definition.Parameters = map[string]any{"type": "number"}
	reserved.Tool.Definition.Name = "plugin__fixture__read"
	guest := fixture("plugin__fixture__read")
	guest.Owner = Owner{Plugin, "fixture", 1}
	for _, regs := range [][]Registration{nil, {fixture("host_tool")}, {a, foreign}, {a, later}, {a, invalid}, {a, reserved}, {guest}, {a, guest}} {
		if g, err := registry.PrepareBuiltin(regs...); g != nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid native group: %v %v", g, err)
		}
	}
	if _, err := registry.PrepareBuiltin(a, a); !errors.Is(err, ErrConflict) || registry.nextID != 0 {
		t.Fatalf("invalid group reserved identities: %v", err)
	}
	first, err := registry.PrepareBuiltin(a, b)
	if err != nil {
		t.Fatal(err)
	}
	conflict, err := registry.Register(fixture("read"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Publish(t.Context(), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, s := registry.Snapshot(t.Context(), nil); s.Has("lookup") || !s.Owns(conflict, "read") {
		t.Fatal("partial publication on conflict")
	}
	conflict.Dispose()
	if err := first.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	oldCtx, old := registry.Snapshot(t.Context(), nil)
	partial, err := registry.PrepareBuiltin(later)
	if err != nil {
		t.Fatal(err)
	}
	if err := partial.Publish(t.Context(), []Handle{first.Handle("read")}, nil); !errors.Is(err, ErrConflict) {
		t.Fatal("allowed replacement of only one member", err)
	}
	partial.Dispose()
	a.Owner.Generation++
	second, err := registry.PrepareBuiltin(a, later)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Publish(t.Context(), first.Handles(), nil); err != nil {
		t.Fatal(err)
	}
	first.Dispose()
	ctx, current := registry.Snapshot(t.Context(), nil)
	for _, name := range []string{"lookup", "read"} {
		if old.Available(oldCtx, name) || !current.Available(ctx, name) || !current.Owns(second.Handle(name), name) {
			t.Fatal("wrong live generation", name)
		}
	}
	checks := 0
	_, view := registry.Snapshot(t.Context(), func(context.Context, string) bool {
		checks++
		if checks == 2 {
			second.Dispose()
		}
		return true
	})
	second.Dispose()
	if len(view.Tools()) != 0 || current.Available(ctx, "read") || current.Available(ctx, "lookup") {
		t.Fatal("retired group survived filtering or dispatch")
	}
}

func TestBuiltinNamesDoNotGrantStickerPolicy(t *testing.T) {
	var registry Registry
	send, steal := fixture("send_sticker"), fixture("steal_sticker")
	send.Owner, steal.Owner = Owner{Builtin, "fixture", 1}, Owner{Builtin, "fixture", 1}
	group, err := registry.PrepareBuiltin(send, steal)
	if err != nil {
		t.Fatal(err)
	}
	if group.IsStickerGroup(&registry) {
		t.Fatal("matching tool names granted the trusted sticker alias policy")
	}
	trusted, err := registry.PrepareSticker(aliasRegistration("send_sticker"), aliasRegistration("steal_sticker"))
	if err != nil || !trusted.IsStickerGroup(&registry) {
		t.Fatalf("verified sticker group rejected: %v", err)
	}
}

func TestPluginGroupReplacement(t *testing.T) {
	var registry, foreign Registry
	const send, steal = "send_sticker", "steal_sticker"
	var retired atomic.Bool
	prepare := func(generation uint64) *PluginGroup {
		t.Helper()
		a, b := aliasRegistration(send), aliasRegistration(steal)
		a.Owner.Generation, b.Owner.Generation = generation, generation
		check := func(context.Context) error {
			if generation == 1 && retired.Load() {
				return ErrUnavailable
			}
			return nil
		}
		a.Check, b.Check = check, check
		g, err := registry.PrepareSticker(a, b)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	old := prepare(1)
	if err := old.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	oldCtx, oldView := registry.Snapshot(t.Context(), nil)
	previous := []Handle{old.Handle(send), old.Handle(steal)}
	next := prepare(2)
	other, err := foreign.RegisterStickerAlias(aliasRegistration(steal))
	if err != nil {
		t.Fatal(err)
	}
	unexpected := func() { t.Error("published a conflicting or canceled group") }
	for _, handles := range [][]Handle{nil, previous[:1], {previous[0], previous[0]}, {previous[0], other}} {
		if !errors.Is(next.Publish(t.Context(), handles, unexpected), ErrConflict) {
			t.Fatal("accepted incomplete replacement")
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(next.Publish(canceled, previous, unexpected), context.Canceled) || !oldView.Available(oldCtx, send) || !oldView.Available(oldCtx, steal) {
		t.Fatal("cancellation disturbed the previous group")
	}
	// Switch between the two live visibility checks. The registry must not
	// hold a lock over policy code or return a half-retired view.
	checks := 0
	ctx, view := registry.Snapshot(t.Context(), func(context.Context, string) bool {
		checks++
		if checks == 2 {
			if err := next.Publish(t.Context(), previous, func() { retired.Store(true) }); err != nil {
				t.Fatal(err)
			}
		}
		return true
	})
	for _, handle := range previous {
		handle.Dispose()
	}
	if err := prepare(3).Publish(t.Context(), previous, unexpected); !errors.Is(err, ErrConflict) {
		t.Fatal("stale handles replaced a successor")
	}
	for _, name := range []string{send, steal} {
		if !oldView.Owns(old.Handle(name), name) || oldView.Available(oldCtx, name) || !view.Owns(next.Handle(name), name) || !view.Available(ctx, name) {
			t.Fatalf("mixed or unavailable group: %s", name)
		}
	}
}
