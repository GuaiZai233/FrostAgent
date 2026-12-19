package pluginlife

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(id string, activate func(context.Context, *Run) error, deps ...Key) Definition {
	return Definition{ID: id, Version: "1", Source: Native, Activate: activate, Requires: deps}
}
func register(t *testing.T, m *Manager, d Definition) {
	t.Helper()
	if err := m.Register(t.Context(), d, true); err != nil {
		t.Fatal(err)
	}
}
func state(t *testing.T, m *Manager, id string, want State) Status {
	t.Helper()
	s, ok := m.Status(id)
	if !ok || s.State != want || s.Enabled != (want != Disabled) {
		t.Fatalf("%s: got %+v, want %v", id, s, want)
	}
	return s
}
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("event did not arrive")
		panic("unreachable")
	}
}
func export(_ context.Context, r *Run) error {
	return r.Provide("value", func(context.Context, any) (any, error) { return r.Generation, nil })
}
func TestDependencyRecoveryAndOptionalChanges(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	base, middle := Key{"base", "value"}, Key{"middle", "value"}
	var last Service
	var releases []string
	register(t, m, fixture("leaf", func(_ context.Context, r *Run) error {
		last = r.Service(middle)
		r.Own(func() error { releases = append(releases, "leaf"); return nil })
		return nil
	}, middle))
	register(t, m, fixture("middle", func(_ context.Context, r *Run) error {
		h := r.Service(base)
		r.Own(func() error { releases = append(releases, "middle"); return nil })
		return r.Provide("value", h.Call)
	}, base))
	events := make(chan Service, 8)
	opt := fixture("observer", export)
	opt.Optional = []Key{base}
	opt.Changed = func(r *Run, k Key, h Service) { m.Status(k.Plugin); events <- h }
	register(t, m, opt)
	generation := state(t, m, "observer", Active).Generation
	state(t, m, "middle", Waiting)
	state(t, m, "leaf", Waiting)
	register(t, m, fixture("base", export))
	old := last
	first := state(t, m, "base", Active).Generation
	if !receive(t, events).Available() {
		t.Fatal("optional service not supplied")
	}
	if got, err := old.Call(t.Context(), nil); err != nil || got != first {
		t.Fatal(got, err)
	}
	next, err := m.Prepare(t.Context(), "base", first)
	if err != nil {
		t.Fatal(err)
	}
	if !old.Available() {
		t.Fatal("preparation disturbed active generation")
	}
	if err := next.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !receive(t, events).Available() || old.Available() || !slices.Equal(releases, []string{"leaf", "middle"}) {
		t.Fatal(releases)
	}
	if got, err := last.Call(t.Context(), nil); err != nil || got != next.Generation {
		t.Fatal(got, err)
	}
	if err := m.Disable("base"); err != nil {
		t.Fatal(err)
	}
	if receive(t, events).Available() {
		t.Fatal("optional service survived")
	}
	state(t, m, "leaf", Waiting)
	state(t, m, "middle", Waiting)
	state(t, m, "base", Disabled)
	if err := m.Disable("leaf"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(t.Context(), "base"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "leaf", Disabled)
	state(t, m, "middle", Active)
	if !receive(t, events).Available() || state(t, m, "observer", Active).Generation != generation {
		t.Fatal("optional change restarted consumer")
	}
	if err := m.Remove("base"); !errors.Is(err, ErrConflict) {
		t.Fatal("removed compiled-in provider", err)
	}
	if _, err := old.Call(t.Context(), nil); !errors.Is(err, ErrRetired) {
		t.Fatal("old service revived")
	}
}

func TestFailureCycleAndRollback(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	register(t, m, fixture("a", export, Key{"b", "value"}))
	if err := m.Register(t.Context(), fixture("b", export, Key{"a", "value"}), true); !errors.Is(err, ErrCycle) {
		t.Fatal(err)
	}
	state(t, m, "a", Waiting)
	var attempts int
	var cleanup []int
	failure := errors.New("fixture")
	d := fixture("b", func(ctx context.Context, r *Run) error {
		attempts++
		r.Own(func() error { m.Status("a"); cleanup = append(cleanup, 1); return nil })
		r.Own(func() error { cleanup = append(cleanup, 2); panic(failure) })
		if err := export(ctx, r); err != nil {
			return err
		}
		switch attempts {
		case 1:
			panic(failure)
		case 3:
			return failure
		case 4:
			return r.Stage(func(context.Context, *Run) error { return failure }, nil)
		}
		return nil
	})
	if err := m.Register(t.Context(), d, true); err == nil || !slices.Equal(cleanup, []int{2, 1}) {
		t.Fatal(err, cleanup)
	}
	state(t, m, "b", Failed)
	state(t, m, "a", Waiting)
	register(t, m, fixture("unrelated", export))
	if attempts != 1 {
		t.Fatal("replayed failure")
	}
	if err := m.Enable(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	generation := state(t, m, "b", Active).Generation
	consumer := state(t, m, "a", Active).Generation
	if _, err := m.Prepare(t.Context(), "b", generation); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	candidate, err := m.Prepare(t.Context(), "b", generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if state(t, m, "b", Active).Generation != generation || state(t, m, "a", Active).Generation != consumer {
		t.Fatal("rollback invalidated old generation")
	}
	if err := m.Close(); err == nil || len(cleanup) != 8 {
		t.Fatal("lost cleanup fault", err, cleanup)
	}
}

func TestWorkerFaultAndConcurrentRevocation(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	started, drained := make(chan struct{}), make(chan struct{})
	var h Service
	var calls atomic.Int32
	register(t, m, fixture("owner", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(drained); return nil })
		return r.Provide("block", func(ctx context.Context, _ any) (any, error) {
			calls.Add(1)
			close(started)
			<-ctx.Done()
			return "stale", nil
		})
	}))
	key := Key{"owner", "block"}
	register(t, m, fixture("client", func(ctx context.Context, r *Run) error { h = r.Service(key); return nil }, key))
	result := make(chan error, 1)
	go func() { _, err := h.Call(t.Context(), nil); result <- err }()
	receive(t, started)
	if err := m.Disable("owner"); err != nil {
		t.Fatal(err)
	}
	receive(t, drained)
	if err := receive(t, result); !errors.Is(err, ErrRetired) || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	released := make(chan struct{})
	register(t, m, fixture("timer", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(released); return nil })
		return r.Every(time.Millisecond, func(context.Context) error { panic("fixture") })
	}))
	receive(t, released)
	state(t, m, "timer", Failed)
}

func TestDependencyLossDuringPreparation(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	register(t, m, fixture("source", export))
	key := Key{"source", "value"}
	var starts, stops atomic.Int32
	entered := make(chan struct{})
	register(t, m, fixture("consumer", func(ctx context.Context, r *Run) error {
		r.Own(func() error { stops.Add(1); return nil })
		if starts.Add(1) == 2 {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		return r.Provide("derived", r.Service(key).Call)
	}, key))
	old := state(t, m, "consumer", Active)
	pending := make(chan error, 1)
	go func() { _, err := m.Prepare(t.Context(), "consumer", old.Generation); pending <- err }()
	receive(t, entered)
	if err := m.Disable("source"); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, pending); !errors.Is(err, context.Canceled) || stops.Load() != 2 {
		t.Fatal("candidate and live consumer were not drained", err, stops.Load())
	}
	state(t, m, "consumer", Waiting)
	if err := m.Enable(t.Context(), "source"); err != nil {
		t.Fatal(err)
	}
	if got := state(t, m, "consumer", Active); got.Generation == old.Generation || starts.Load() != 3 {
		t.Fatal(got, starts.Load())
	}
	if _, err := m.Prepare(t.Context(), "consumer", old.Generation); !errors.Is(err, ErrConflict) {
		t.Fatal("stale replacement", err)
	}
}

func TestConcurrentLifecycle(t *testing.T) {
	m := New(t.Context(), nil)
	var acquired, released atomic.Int32
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		acquired.Add(1)
		r.Own(func() error { released.Add(1); return nil })
		return export(ctx, r)
	}))
	register(t, m, fixture("client", export, Key{"provider", "value"}))
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 50 {
				s, _ := m.Status("provider")
				if c, err := m.Prepare(t.Context(), "provider", s.Generation); err == nil {
					_ = c.Commit(t.Context())
				}
				_ = m.Disable("provider")
				_ = m.Enable(t.Context(), "provider")
			}
		})
	}
	wg.Wait()
	state(t, m, "provider", Active)
	state(t, m, "client", Active)
	s, _ := m.Status("provider")
	candidate, err := m.Prepare(t.Context(), "provider", s.Generation)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		wg.Go(func() {
			if err := m.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if candidate.Commit(t.Context()) == nil || acquired.Load() != released.Load() {
		t.Fatal(acquired.Load(), released.Load())
	}
}

func TestHeldGenerationHiddenFromConcurrentLookupAndReconcile(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var held, observer *Run
	key := Key{"provider", "value"}
	register(t, m, fixture(key.Plugin, func(ctx context.Context, r *Run) error {
		held = r
		if err := r.Hold(); err != nil {
			return err
		}
		return export(ctx, r)
	}))
	optional := fixture("observer", func(_ context.Context, r *Run) error { observer = r; return nil })
	optional.Optional = []Key{key}
	register(t, m, optional)
	register(t, m, fixture("consumer", export, key))
	state(t, m, key.Plugin, Starting)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			m.reconcile()
			if observer.Service(key).Available() || held.Active() {
				t.Error("service visible before release")
			}
			if _, err := m.Prepare(t.Context(), key.Plugin, held.Generation); !errors.Is(err, ErrConflict) {
				t.Error("reloaded held generation", err)
			}
		})
	}
	wg.Wait()
	state(t, m, "consumer", Waiting)
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	state(t, m, "consumer", Active)
	if !observer.Service(key).Available() || held.Release() == nil {
		t.Fatal("wrong release boundary")
	}
}
