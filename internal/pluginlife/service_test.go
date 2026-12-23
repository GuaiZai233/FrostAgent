package pluginlife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func publicDefinition(id string, provides []string, activate func(context.Context, *Run) error) Definition {
	return Definition{ID: id, Version: "1", Source: Native, ProvidesServices: provides, Activate: activate}
}

func TestPublicServiceRequiredOptionalAndRecovery(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	type notification struct {
		service string
		value   any
		err     error
	}
	notifications := make(chan notification, 8)
	var consumerStarts atomic.Int32
	var consumerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"catalog"},
		Activate: func(_ context.Context, r *Run) error {
			consumerStarts.Add(1)
			consumerHandle = r.ServiceByName("catalog")
			if !consumerHandle.Available() {
				return errors.New("required public service unavailable")
			}
			return nil
		},
	}
	register(t, m, consumer)
	state(t, m, "consumer", Waiting)

	var observerGeneration uint64
	observer := Definition{
		ID: "observer", Version: "1", Source: Native, OptionalServices: []string{"catalog"},
		ChangedService: func(_ *Run, name string, service Service) {
			value, err := service.CallOperation(context.Background(), "read", nil)
			notifications <- notification{service: name, value: value, err: err}
		},
	}
	observer.Activate = func(_ context.Context, r *Run) error {
		observerGeneration = r.Generation
		if service := r.ServiceByName("catalog"); service.Available() {
			t.Error("optional service available before provider")
		}
		return nil
	}
	register(t, m, observer)
	state(t, m, "observer", Active)

	var providerRun *Run
	provider := publicDefinition("alpha", []string{"catalog"}, func(_ context.Context, r *Run) error {
		providerRun = r
		return r.ProvideService("catalog", map[string]Handler{
			"read": func(_ context.Context, _ any) (any, error) {
				return fmt.Sprintf("%s/read/%d", r.ID(), r.Generation), nil
			},
			"write": func(_ context.Context, input any) (any, error) {
				return fmt.Sprintf("%s/write/%v", r.ID(), input), nil
			},
		})
	})
	register(t, m, provider)
	alpha := state(t, m, "alpha", Active)
	consumerStatus := state(t, m, "consumer", Active)
	if consumerStarts.Load() != 1 {
		t.Fatalf("consumer activation count %d", consumerStarts.Load())
	}
	change := receive(t, notifications)
	if change.service != "catalog" || change.err != nil || change.value != fmt.Sprintf("alpha/read/%d", alpha.Generation) {
		t.Fatalf("unexpected optional change: %+v", change)
	}
	if got, err := consumerHandle.CallOperation(t.Context(), "read", nil); err != nil || got != fmt.Sprintf("alpha/read/%d", alpha.Generation) {
		t.Fatalf("read operation: %v %v", got, err)
	}
	if got, err := consumerHandle.CallOperation(t.Context(), "write", "payload"); err != nil || got != "alpha/write/payload" {
		t.Fatalf("write operation: %v %v", got, err)
	}
	status, ok := m.ServiceStatus("catalog")
	if !ok || status.ProviderID != "alpha" || status.Generation != alpha.Generation || status.Held ||
		!slices.Equal(status.Operations, []string{"read", "write"}) {
		t.Fatalf("service status: %+v %t", status, ok)
	}

	oldHandle := consumerHandle
	if err := m.Disable("alpha"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "consumer", Waiting)
	state(t, m, "alpha", Disabled)
	if got := state(t, m, "observer", Active).Generation; got != observerGeneration {
		t.Fatalf("optional observer restarted: %d != %d", got, observerGeneration)
	}
	change = receive(t, notifications)
	if change.service != "catalog" || !errors.Is(change.err, ErrRetired) {
		t.Fatalf("unexpected disappearance change: %+v", change)
	}
	if oldHandle.Available() {
		t.Fatal("old handle survived provider disable")
	}
	if _, err := oldHandle.CallOperation(t.Context(), "read", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old handle after disable: %v", err)
	}
	if _, ok := m.ServiceStatus("catalog"); ok {
		t.Fatal("disabled provider remains in registry")
	}

	if err := m.Enable(t.Context(), "alpha"); err != nil {
		t.Fatal(err)
	}
	alpha = state(t, m, "alpha", Active)
	if fresh := state(t, m, "consumer", Active); fresh.Generation == consumerStatus.Generation {
		t.Fatalf("consumer generation was reused: %+v", fresh)
	}
	if consumerStarts.Load() != 2 {
		t.Fatalf("consumer did not recover once: %d", consumerStarts.Load())
	}
	if got, err := consumerHandle.CallOperation(t.Context(), "read", nil); err != nil || got != fmt.Sprintf("alpha/read/%d", alpha.Generation) {
		t.Fatalf("recovered read: %v %v", got, err)
	}
	if _, err := oldHandle.CallOperation(t.Context(), "read", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old handle acquired new provider: %v", err)
	}
	change = receive(t, notifications)
	if change.err != nil || change.value != fmt.Sprintf("alpha/read/%d", alpha.Generation) {
		t.Fatalf("recovery change: %+v", change)
	}
	if got := state(t, m, "observer", Active).Generation; got != observerGeneration {
		t.Fatalf("optional observer restarted on recovery: %d != %d", got, observerGeneration)
	}
	if providerRun == nil || alpha.Generation != providerRun.Generation {
		t.Fatalf("unexpected provider generation: %+v %+v", alpha, providerRun)
	}
}

func TestPublicServiceUserDisableNotAutoEnabled(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var starts atomic.Int32
	var handle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"catalog"},
		Activate: func(_ context.Context, r *Run) error {
			starts.Add(1)
			handle = r.ServiceByName("catalog")
			return nil
		},
	}
	provider := publicDefinition("provider", []string{"catalog"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("catalog", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "value", nil },
		})
	})
	register(t, m, provider)
	register(t, m, consumer)
	state(t, m, "consumer", Active)
	if err := m.Disable("consumer"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "consumer", Disabled)
	if err := m.Disable("provider"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(t.Context(), "provider"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "provider", Active)
	state(t, m, "consumer", Disabled)
	if starts.Load() != 1 {
		t.Fatalf("user-disabled consumer was auto enabled: %d", starts.Load())
	}
	if handle.Available() {
		t.Fatal("disabled consumer retained handle")
	}
	if err := m.Enable(t.Context(), "consumer"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "consumer", Active)
	if starts.Load() != 2 {
		t.Fatalf("explicit enable did not start consumer: %d", starts.Load())
	}
	if value, err := handle.CallOperation(t.Context(), "value", nil); err != nil || value != "value" {
		t.Fatalf("explicit recovery call: %v %v", value, err)
	}
}

func TestPublicServiceStaleHandleAndNoReplay(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	entered := make(chan struct{})
	var oldCalls, newCalls atomic.Int32
	var consumerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"work"},
		Activate: func(_ context.Context, r *Run) error {
			consumerHandle = r.ServiceByName("work")
			return nil
		},
	}
	first := publicDefinition("first", []string{"work"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("work", map[string]Handler{
			"run": func(ctx context.Context, _ any) (any, error) {
				oldCalls.Add(1)
				close(entered)
				<-ctx.Done()
				return "late", nil
			},
		})
	})
	register(t, m, first)
	register(t, m, consumer)
	oldHandle := consumerHandle
	result := make(chan error, 1)
	go func() {
		_, err := oldHandle.CallOperation(t.Context(), "run", nil)
		result <- err
	}()
	receive(t, entered)
	if err := m.Disable("first"); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, result); !errors.Is(err, ErrRetired) {
		t.Fatalf("in-flight call after provider disable: %v", err)
	}
	if oldCalls.Load() != 1 || oldHandle.Available() {
		t.Fatalf("old call state: calls=%d available=%t", oldCalls.Load(), oldHandle.Available())
	}
	state(t, m, "consumer", Waiting)

	second := publicDefinition("second", []string{"work"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("work", map[string]Handler{
			"run": func(context.Context, any) (any, error) {
				newCalls.Add(1)
				return "fresh", nil
			},
		})
	})
	register(t, m, second)
	state(t, m, "consumer", Active)
	fresh := consumerHandle
	if !fresh.Available() {
		t.Fatal("replacement service unavailable")
	}
	if value, err := fresh.CallOperation(t.Context(), "run", nil); err != nil || value != "fresh" {
		t.Fatalf("replacement call: %v %v", value, err)
	}
	if oldCalls.Load() != 1 || newCalls.Load() != 1 {
		t.Fatalf("replayed business operation: old=%d new=%d", oldCalls.Load(), newCalls.Load())
	}
	if _, err := oldHandle.CallOperation(t.Context(), "run", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("stale handle reached replacement: %v", err)
	}
	if oldCalls.Load() != 1 || newCalls.Load() != 1 {
		t.Fatalf("stale handle invoked replacement: old=%d new=%d", oldCalls.Load(), newCalls.Load())
	}
}

func TestPublicServiceConflictDiagnosticsAndStageNotRun(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	primary := publicDefinition("primary", []string{"shared"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("shared", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "primary", nil },
		})
	})
	register(t, m, primary)
	primaryStatus := state(t, m, "primary", Active)

	var published, cleaned atomic.Int32
	candidate := Definition{
		ID: "candidate", Version: "1", Source: Native, ProvidesServices: []string{"shared"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error { cleaned.Add(1); return nil }); err != nil {
				return err
			}
			if err := r.ProvideService("shared", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "candidate", nil },
			}); err != nil {
				return err
			}
			return r.Stage(func(context.Context, *Run) error {
				published.Add(1)
				return nil
			}, nil)
		},
	}
	err := m.Register(t.Context(), candidate, true)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict not reported as ErrConflict: %v", err)
	}
	var conflict *ServiceConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("structured conflict missing: %v", err)
	}
	if conflict.Service != "shared" || conflict.ProviderID != "primary" || conflict.ProviderGeneration != primaryStatus.Generation ||
		conflict.CandidateID != "candidate" || conflict.CandidateGeneration == 0 {
		t.Fatalf("unexpected conflict: %+v", conflict)
	}
	if published.Load() != 0 || cleaned.Load() != 1 {
		t.Fatalf("stage ran or cleanup lost: published=%d cleaned=%d", published.Load(), cleaned.Load())
	}
	if got := state(t, m, "primary", Active); got.Generation != primaryStatus.Generation {
		t.Fatalf("healthy provider disturbed: %+v", got)
	}
	failed := state(t, m, "candidate", Failed)
	if !errors.Is(failed.Err, ErrConflict) {
		t.Fatalf("failed slot lost conflict diagnosis: %v", failed.Err)
	}
	status, ok := m.ServiceStatus("shared")
	if !ok || status.ProviderID != "primary" || status.Generation != primaryStatus.Generation {
		t.Fatalf("registry changed after conflict: %+v %t", status, ok)
	}
}

func TestPublicServiceSameIDReplacementMultiServiceRollback(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var activations, cleanups, consumerStarts atomic.Int32
	publishRejected := errors.New("publish rejected")
	definition := Definition{
		ID: "multi", Version: "1", Source: Native, ProvidesServices: []string{"one", "two"},
	}
	definition.Activate = func(_ context.Context, r *Run) error {
		attempt := activations.Add(1)
		if err := r.Own(func() error { cleanups.Add(1); return nil }); err != nil {
			return err
		}
		operations := map[string]Handler{
			"value": func(context.Context, any) (any, error) {
				return fmt.Sprintf("attempt-%d/generation-%d", attempt, r.Generation), nil
			},
		}
		if err := r.ProvideService("one", operations); err != nil {
			return err
		}
		if err := r.ProvideService("two", operations); err != nil {
			return err
		}
		if attempt == 3 {
			return r.Stage(func(context.Context, *Run) error { return publishRejected }, nil)
		}
		return nil
	}
	var oneHandle, twoHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"one", "two"},
		Activate: func(_ context.Context, r *Run) error {
			consumerStarts.Add(1)
			oneHandle = r.ServiceByName("one")
			twoHandle = r.ServiceByName("two")
			return nil
		},
	}
	register(t, m, consumer)
	state(t, m, "consumer", Waiting)
	register(t, m, definition)
	firstStatus := state(t, m, "multi", Active)
	firstConsumer := state(t, m, "consumer", Active)
	oldOne, oldTwo := oneHandle, twoHandle
	if got, err := oldOne.CallOperation(t.Context(), "value", nil); err != nil || got != fmt.Sprintf("attempt-1/generation-%d", firstStatus.Generation) {
		t.Fatalf("initial one operation: %v %v", got, err)
	}
	if got, err := oldTwo.CallOperation(t.Context(), "value", nil); err != nil || got != fmt.Sprintf("attempt-1/generation-%d", firstStatus.Generation) {
		t.Fatalf("initial two operation: %v %v", got, err)
	}

	candidate, err := m.Prepare(t.Context(), "multi", firstStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if !oldOne.Available() || !oldTwo.Available() {
		t.Fatal("preparation disturbed live services")
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	secondStatus := state(t, m, "multi", Active)
	if secondStatus.Generation == firstStatus.Generation {
		t.Fatal("replacement reused generation")
	}
	secondConsumer := state(t, m, "consumer", Active)
	if secondConsumer.Generation == firstConsumer.Generation {
		t.Fatal("consumer did not restart for replacement")
	}
	if _, err := oldOne.CallOperation(t.Context(), "value", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old one handle survived: %v", err)
	}
	if _, err := oldTwo.CallOperation(t.Context(), "value", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old two handle survived: %v", err)
	}
	for name, handle := range map[string]Service{"one": oneHandle, "two": twoHandle} {
		value, err := handle.CallOperation(t.Context(), "value", nil)
		if err != nil || value != fmt.Sprintf("attempt-2/generation-%d", secondStatus.Generation) {
			t.Fatalf("replacement %s operation: %v %v", name, value, err)
		}
		status, ok := m.ServiceStatus(name)
		if !ok || status.ProviderID != "multi" || status.Generation != secondStatus.Generation {
			t.Fatalf("replacement %s status: %+v %t", name, status, ok)
		}
	}
	liveOne, liveTwo := oneHandle, twoHandle

	rejected, err := m.Prepare(t.Context(), "multi", secondStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := rejected.Commit(t.Context()); !errors.Is(err, publishRejected) {
		t.Fatalf("expected failed publication: %v", err)
	}
	if current := state(t, m, "multi", Active); current.Generation != secondStatus.Generation {
		t.Fatalf("failed replacement disturbed live generation: %+v", current)
	}
	if got := state(t, m, "consumer", Active); got.Generation != secondConsumer.Generation {
		t.Fatalf("failed replacement restarted consumer: %+v", got)
	}
	for name, handle := range map[string]Service{"one": liveOne, "two": liveTwo} {
		if !handle.Available() {
			t.Fatalf("rollback invalidated %s handle", name)
		}
		value, err := handle.CallOperation(t.Context(), "value", nil)
		if err != nil || value != fmt.Sprintf("attempt-2/generation-%d", secondStatus.Generation) {
			t.Fatalf("rollback %s operation: %v %v", name, value, err)
		}
		status, ok := m.ServiceStatus(name)
		if !ok || status.Generation != secondStatus.Generation {
			t.Fatalf("rollback %s status: %+v %t", name, status, ok)
		}
	}
	if consumerStarts.Load() != 2 || cleanups.Load() != 2 {
		t.Fatalf("unexpected rollback activity: starts=%d cleanups=%d", consumerStarts.Load(), cleanups.Load())
	}
}

func TestPublicServiceMultiServiceConflictAtomic(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	beta := publicDefinition("beta", []string{"two"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("two", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "beta", nil },
		})
	})
	register(t, m, beta)
	betaStatus := state(t, m, "beta", Active)
	var consumerHandleOne, consumerHandleTwo Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"one", "two"},
		Activate: func(_ context.Context, r *Run) error {
			consumerHandleOne = r.ServiceByName("one")
			consumerHandleTwo = r.ServiceByName("two")
			return nil
		},
	}
	register(t, m, consumer)
	state(t, m, "consumer", Waiting)

	var cleaned atomic.Int32
	alpha := Definition{
		ID: "alpha", Version: "1", Source: Native, ProvidesServices: []string{"one", "two"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error { cleaned.Add(1); return nil }); err != nil {
				return err
			}
			operations := map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "alpha", nil },
			}
			if err := r.ProvideService("one", operations); err != nil {
				return err
			}
			return r.ProvideService("two", operations)
		},
	}
	err := m.Register(t.Context(), alpha, true)
	var conflict *ServiceConflict
	if !errors.Is(err, ErrConflict) || !errors.As(err, &conflict) || conflict.Service != "two" || conflict.ProviderID != "beta" || conflict.ProviderGeneration != betaStatus.Generation {
		t.Fatalf("unexpected multi-service conflict: %v %+v", err, conflict)
	}
	if cleaned.Load() != 1 {
		t.Fatalf("candidate cleanup count: %d", cleaned.Load())
	}
	if _, ok := m.ServiceStatus("one"); ok {
		t.Fatal("partially published service remained after conflict")
	}
	if status, ok := m.ServiceStatus("two"); !ok || status.ProviderID != "beta" {
		t.Fatalf("existing provider changed: %+v %t", status, ok)
	}
	state(t, m, "beta", Active)
	state(t, m, "consumer", Waiting)

	if err := m.Disable("beta"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(t.Context(), "alpha"); err != nil {
		t.Fatal(err)
	}
	alphaStatus := state(t, m, "alpha", Active)
	state(t, m, "consumer", Active)
	one, okOne := m.ServiceStatus("one")
	two, okTwo := m.ServiceStatus("two")
	if !okOne || !okTwo || one.ProviderID != "alpha" || two.ProviderID != "alpha" || one.Generation != alphaStatus.Generation || two.Generation != alphaStatus.Generation {
		t.Fatalf("multi-service publication not atomic: one=%+v two=%+v", one, two)
	}
	if value, err := consumerHandleOne.CallOperation(t.Context(), "value", nil); err != nil || value != "alpha" {
		t.Fatalf("one call: %v %v", value, err)
	}
	if value, err := consumerHandleTwo.CallOperation(t.Context(), "value", nil); err != nil || value != "alpha" {
		t.Fatalf("two call: %v %v", value, err)
	}
}

func TestPublicServiceConcurrentCandidatesConflict(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var cleanups atomic.Int32
	makeDefinition := func(id string) Definition {
		return Definition{
			ID: id, Version: "1", Source: Native, ProvidesServices: []string{"race"},
			Activate: func(ctx context.Context, r *Run) error {
				if err := r.Own(func() error { cleanups.Add(1); return nil }); err != nil {
					return err
				}
				if err := r.ProvideService("race", map[string]Handler{
					"id": func(context.Context, any) (any, error) { return id, nil },
				}); err != nil {
					return err
				}
				ready <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
	}
	type result struct {
		id  string
		err error
	}
	results := make(chan result, 2)
	for _, id := range []string{"candidate-a", "candidate-b"} {
		go func() {
			results <- result{id: id, err: m.Register(t.Context(), makeDefinition(id), true)}
		}()
	}
	receive(t, ready)
	receive(t, ready)
	close(release)
	first, second := receive(t, results), receive(t, results)
	if first.id == second.id {
		t.Fatalf("duplicate result IDs: %+v / %+v", first, second)
	}
	winner, loser := "", ""
	var conflict *ServiceConflict
	for _, result := range []result{first, second} {
		switch {
		case result.err == nil:
			if winner != "" {
				t.Fatalf("multiple winners: %+v / %+v", first, second)
			}
			winner = result.id
		case errors.Is(result.err, ErrConflict):
			if loser != "" || !errors.As(result.err, &conflict) {
				t.Fatalf("invalid conflict result: %+v", result)
			}
			loser = result.id
		default:
			t.Fatalf("unexpected result: %+v", result)
		}
	}
	if winner == "" || loser == "" {
		t.Fatalf("expected exactly one winner: %+v / %+v", first, second)
	}
	if conflict.Service != "race" || conflict.ProviderID != winner || conflict.CandidateID != loser || conflict.CandidateGeneration == 0 {
		t.Fatalf("unexpected conflict: %+v winner=%s loser=%s", conflict, winner, loser)
	}
	if state(t, m, winner, Active).Generation != conflict.ProviderGeneration {
		t.Fatalf("winner generation drifted: %+v", conflict)
	}
	state(t, m, loser, Failed)
	if cleanups.Load() != 1 {
		t.Fatalf("loser cleanup count: %d", cleanups.Load())
	}
	status, ok := m.ServiceStatus("race")
	if !ok || status.ProviderID != winner || status.Generation != conflict.ProviderGeneration {
		t.Fatalf("registry owner: %+v %t", status, ok)
	}
}

func TestPublicServiceStagePreparedConflictBeforeCommit(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	aPrepared := make(chan struct{})
	releaseA := make(chan struct{})
	var aCommit, bCommit, aRelease, aCleanup atomic.Int32
	a := Definition{
		ID: "a", Version: "1", Source: Native, ProvidesServices: []string{"shared"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error { aCleanup.Add(1); return nil }); err != nil {
				return err
			}
			if err := r.ProvideService("shared", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "a", nil },
			}); err != nil {
				return err
			}
			return r.StagePrepared(func(ctx context.Context, _ *Run) (func(), func(context.Context, *Run) error, error) {
				close(aPrepared)
				select {
				case <-releaseA:
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
				return func() { aRelease.Add(1) }, func(context.Context, *Run) error {
					aCommit.Add(1)
					return nil
				}, nil
			}, nil)
		},
	}
	b := Definition{
		ID: "b", Version: "1", Source: Native, ProvidesServices: []string{"shared"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error { return nil }); err != nil {
				return err
			}
			if err := r.ProvideService("shared", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "b", nil },
			}); err != nil {
				return err
			}
			return r.StagePrepared(func(context.Context, *Run) (func(), func(context.Context, *Run) error, error) {
				return func() {}, func(context.Context, *Run) error {
					bCommit.Add(1)
					return nil
				}, nil
			}, nil)
		},
	}
	aResult := make(chan error, 1)
	go func() { aResult <- m.Register(t.Context(), a, true) }()
	receive(t, aPrepared)
	bResult := make(chan error, 1)
	go func() { bResult <- m.Register(t.Context(), b, true) }()
	if err := receive(t, bResult); err != nil {
		t.Fatalf("competing candidate blocked by preparation: %v", err)
	}
	bStatus := state(t, m, "b", Active)
	if bCommit.Load() != 1 {
		t.Fatalf("competing candidate did not commit: %d", bCommit.Load())
	}
	if status, ok := m.ServiceStatus("shared"); !ok || status.ProviderID != "b" || status.Generation != bStatus.Generation {
		t.Fatalf("registry did not publish b: %+v %t", status, ok)
	}
	close(releaseA)
	err := receive(t, aResult)
	var conflict *ServiceConflict
	if !errors.Is(err, ErrConflict) || !errors.As(err, &conflict) || conflict.ProviderID != "b" || conflict.CandidateID != "a" {
		t.Fatalf("late conflict diagnosis: %v %+v", err, conflict)
	}
	if aCommit.Load() != 0 || aRelease.Load() != 1 || aCleanup.Load() != 1 {
		t.Fatalf("late conflict crossed commit boundary: commit=%d release=%d cleanup=%d", aCommit.Load(), aRelease.Load(), aCleanup.Load())
	}
	state(t, m, "a", Failed)
	if got := state(t, m, "b", Active); got.Generation != bStatus.Generation {
		t.Fatalf("winner disturbed: %+v", got)
	}
}

func TestPublicServiceDependencyCycleDiagnostics(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	alpha := Definition{
		ID: "alpha", Version: "1", Source: Native,
		ProvidesServices: []string{"alpha-service"}, RequiresServices: []string{"beta-service"},
		Activate: func(context.Context, *Run) error {
			return errors.New("cycle participant must stay waiting")
		},
	}
	if err := m.Register(t.Context(), alpha, true); err != nil {
		t.Fatal(err)
	}
	state(t, m, "alpha", Waiting)
	beta := Definition{
		ID: "beta", Version: "1", Source: Native,
		ProvidesServices: []string{"beta-service"}, RequiresServices: []string{"alpha-service"},
		Activate: func(_ context.Context, r *Run) error {
			return r.ProvideService("beta-service", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "beta", nil },
			})
		},
	}
	err := m.Register(t.Context(), beta, true)
	if !errors.Is(err, ErrCycle) {
		t.Fatalf("service cycle not reported: %v", err)
	}
	var cycle *CycleError
	if !errors.As(err, &cycle) {
		t.Fatalf("missing cycle diagnosis: %v", err)
	}
	if !slices.Equal(cycle.Path, []string{"beta", "alpha", "beta"}) ||
		!slices.Equal(cycle.Services, []string{"alpha-service", "beta-service"}) {
		t.Fatalf("unexpected cycle path: %+v", cycle)
	}
	if _, ok := m.Status("beta"); ok {
		t.Fatal("cyclic registration remained")
	}
	state(t, m, "alpha", Waiting)

	self := Definition{
		ID: "self", Version: "1", Source: Native,
		ProvidesServices: []string{"loop"}, RequiresServices: []string{"loop"},
		Activate: func(context.Context, *Run) error { return nil },
	}
	err = m.Register(t.Context(), self, true)
	cycle = nil
	if !errors.Is(err, ErrCycle) || !errors.As(err, &cycle) {
		t.Fatalf("self service cycle: %v", err)
	}
	if !slices.Equal(cycle.Path, []string{"self", "self"}) || !slices.Equal(cycle.Services, []string{"loop"}) {
		t.Fatalf("unexpected self cycle path: %+v", cycle)
	}
}

func TestPublicServiceInstanceIsolation(t *testing.T) {
	m1, m2 := New(t.Context(), nil), New(t.Context(), nil)
	defer m1.Close()
	defer m2.Close()
	build := func(m *Manager, value string) Service {
		t.Helper()
		var handle Service
		consumer := Definition{
			ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"shared"},
			Activate: func(_ context.Context, r *Run) error {
				handle = r.ServiceByName("shared")
				return nil
			},
		}
		provider := publicDefinition("provider", []string{"shared"}, func(_ context.Context, r *Run) error {
			return r.ProvideService("shared", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return value, nil },
			})
		})
		register(t, m, consumer)
		register(t, m, provider)
		state(t, m, "consumer", Active)
		return handle
	}
	one := build(m1, "instance-one")
	two := build(m2, "instance-two")
	if value, err := one.CallOperation(t.Context(), "value", nil); err != nil || value != "instance-one" {
		t.Fatalf("first instance call: %v %v", value, err)
	}
	if value, err := two.CallOperation(t.Context(), "value", nil); err != nil || value != "instance-two" {
		t.Fatalf("second instance call: %v %v", value, err)
	}
	if err := m1.Disable("provider"); err != nil {
		t.Fatal(err)
	}
	if _, err := one.CallOperation(t.Context(), "value", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("first instance handle survived disable: %v", err)
	}
	if value, err := two.CallOperation(t.Context(), "value", nil); err != nil || value != "instance-two" {
		t.Fatalf("second instance affected by first: %v %v", value, err)
	}
	state(t, m1, "consumer", Waiting)
	state(t, m2, "consumer", Active)
}

func TestPublicServiceHeldGenerationHidden(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var held *Run
	var starts atomic.Int32
	var consumerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"held"},
		Activate: func(_ context.Context, r *Run) error {
			starts.Add(1)
			consumerHandle = r.ServiceByName("held")
			return nil
		},
	}
	register(t, m, consumer)
	state(t, m, "consumer", Waiting)
	var observer *Run
	events := make(chan bool, 4)
	observerDefinition := Definition{
		ID: "observer", Version: "1", Source: Native, OptionalServices: []string{"held"},
		ChangedService: func(_ *Run, _ string, service Service) {
			events <- service.Available()
		},
	}
	observerDefinition.Activate = func(_ context.Context, r *Run) error {
		observer = r
		return nil
	}
	register(t, m, observerDefinition)
	observerStatus := state(t, m, "observer", Active)

	provider := publicDefinition("provider", []string{"held"}, func(_ context.Context, r *Run) error {
		held = r
		if err := r.Hold(); err != nil {
			return err
		}
		return r.ProvideService("held", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "held", nil },
		})
	})
	register(t, m, provider)
	state(t, m, "provider", Starting)
	state(t, m, "consumer", Waiting)
	if starts.Load() != 0 {
		t.Fatalf("held service started consumer: %d", starts.Load())
	}
	if observer.ServiceByName("held").Available() {
		t.Fatal("held service visible to optional lookup")
	}
	status, ok := m.ServiceStatus("held")
	if !ok || status.ProviderID != "provider" || status.Generation != held.Generation || !status.Held {
		t.Fatalf("held service status: %+v %t", status, ok)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	state(t, m, "provider", Active)
	state(t, m, "consumer", Active)
	if starts.Load() != 1 {
		t.Fatalf("released service did not start consumer: %d", starts.Load())
	}
	if available := receive(t, events); !available {
		t.Fatal("optional observer did not see released service")
	}
	if got := state(t, m, "observer", Active).Generation; got != observerStatus.Generation {
		t.Fatalf("optional observer restarted: %d != %d", got, observerStatus.Generation)
	}
	if status, ok := m.ServiceStatus("held"); !ok || status.Held || status.Generation != held.Generation {
		t.Fatalf("released service status: %+v %t", status, ok)
	}
	if value, err := consumerHandle.CallOperation(t.Context(), "value", nil); err != nil || value != "held" {
		t.Fatalf("released service call: %v %v", value, err)
	}
}

func TestPublicServiceErrorContractsDoNotPanic(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	sentinel := errors.New("handler failure")
	cleanupCh := make(chan struct{})
	var consumerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"ops"},
		Activate: func(_ context.Context, r *Run) error {
			consumerHandle = r.ServiceByName("ops")
			return nil
		},
	}
	provider := publicDefinition("provider", []string{"ops"}, func(_ context.Context, r *Run) error {
		if err := r.Own(func() error { close(cleanupCh); return nil }); err != nil {
			return err
		}
		return r.ProvideService("ops", map[string]Handler{
			"echo": func(_ context.Context, input any) (any, error) { return input, nil },
			"fail": func(context.Context, any) (any, error) { return nil, sentinel },
			"panic": func(context.Context, any) (any, error) {
				panic("fixture panic")
			},
		})
	})
	register(t, m, provider)
	register(t, m, consumer)
	state(t, m, "provider", Active)
	state(t, m, "consumer", Active)

	if _, err := consumerHandle.CallOperation(t.Context(), "missing", nil); !errors.Is(err, ErrOperation) {
		t.Fatalf("missing operation: %v", err)
	}
	if _, err := consumerHandle.Call(t.Context(), nil); !errors.Is(err, ErrOperation) {
		t.Fatalf("legacy call on public handle: %v", err)
	}
	if _, err := consumerHandle.CallOperation(t.Context(), "fail", nil); !errors.Is(err, sentinel) {
		t.Fatalf("handler error lost: %v", err)
	}
	state(t, m, "provider", Active)
	if value, err := consumerHandle.CallOperation(t.Context(), "echo", "input"); err != nil || value != "input" {
		t.Fatalf("echo operation: %v %v", value, err)
	}
	if _, err := (Service{}).Call(t.Context(), nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("zero legacy service call: %v", err)
	}
	if _, err := (Service{}).CallOperation(t.Context(), "echo", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("zero public service call: %v", err)
	}

	value, err := consumerHandle.CallOperation(t.Context(), "panic", nil)
	if err == nil || value != nil || !strings.Contains(err.Error(), "service panic") {
		t.Fatalf("handler panic escaped contract: %v %v", value, err)
	}
	receive(t, cleanupCh)
	state(t, m, "provider", Failed)
	state(t, m, "consumer", Waiting)
	if _, err := consumerHandle.CallOperation(t.Context(), "echo", "input"); !errors.Is(err, ErrRetired) {
		t.Fatalf("handle survived provider failure: %v", err)
	}

	var badCleanup atomic.Int32
	bad := Definition{
		ID: "bad-handler", Version: "1", Source: Native, ProvidesServices: []string{"bad"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error { badCleanup.Add(1); return nil }); err != nil {
				return err
			}
			return r.ProvideService("bad", map[string]Handler{"nil": nil})
		},
	}
	if err := m.Register(t.Context(), bad, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("nil operation handler accepted: %v", err)
	}
	if badCleanup.Load() != 1 {
		t.Fatalf("invalid service candidate leaked resources: %d", badCleanup.Load())
	}
	if _, ok := m.ServiceStatus("bad"); ok {
		t.Fatal("invalid service registered")
	}

	missing := Definition{
		ID: "missing", Version: "1", Source: Native, ProvidesServices: []string{"expected"},
		Activate: func(context.Context, *Run) error { return nil },
	}
	if err := m.Register(t.Context(), missing, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing declared service accepted: %v", err)
	}
	if _, ok := m.ServiceStatus("expected"); ok {
		t.Fatal("undeclared publication registered")
	}
	state(t, m, "missing", Failed)

	undeclared := Definition{
		ID: "undeclared", Version: "1", Source: Native,
		Activate: func(_ context.Context, r *Run) error {
			return r.ProvideService("other", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "other", nil },
			})
		},
	}
	if err := m.Register(t.Context(), undeclared, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("undeclared service publication accepted: %v", err)
	}
	if _, ok := m.ServiceStatus("other"); ok {
		t.Fatal("undeclared service registered")
	}
}

func TestPublicServiceDisableWaitsForInFlightAndCleanupOrder(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var order []string
	var providerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"ordered"},
		Activate: func(_ context.Context, r *Run) error {
			if err := r.Own(func() error {
				order = append(order, "consumer")
				return nil
			}); err != nil {
				return err
			}
			providerHandle = r.ServiceByName("ordered")
			return nil
		},
	}
	provider := publicDefinition("provider", []string{"ordered"}, func(_ context.Context, r *Run) error {
		if err := r.Own(func() error {
			order = append(order, "provider")
			return nil
		}); err != nil {
			return err
		}
		if err := r.ProvideService("ordered", map[string]Handler{
			"check": func(context.Context, any) (any, error) {
				close(entered)
				<-release
				return "released", nil
			},
		}); err != nil {
			return err
		}
		return nil
	})
	register(t, m, provider)
	register(t, m, consumer)
	result := make(chan error, 1)
	go func() {
		_, err := providerHandle.CallOperation(t.Context(), "check", nil)
		result <- err
	}()
	receive(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- m.Disable("provider") }()
	select {
	case <-disabled:
		t.Fatal("disable did not wait for in-flight service call")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := receive(t, result); !errors.Is(err, ErrRetired) {
		t.Fatalf("in-flight call during disable: %v", err)
	}
	if err := receive(t, disabled); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"consumer", "provider"}) {
		t.Fatalf("cleanup order: %v", order)
	}
	state(t, m, "consumer", Waiting)
	state(t, m, "provider", Disabled)
}

func TestPublicServiceRemovalSuspendsAndAllowsSuccessor(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var consumerHandle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"removable"},
		Activate: func(_ context.Context, r *Run) error {
			consumerHandle = r.ServiceByName("removable")
			return nil
		},
	}
	provider := Definition{
		ID: "local-one", Version: "1", Source: Local, ProvidesServices: []string{"removable"},
		Activate: func(_ context.Context, r *Run) error {
			return r.ProvideService("removable", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "local", nil },
			})
		},
	}
	register(t, m, provider)
	register(t, m, consumer)
	state(t, m, "consumer", Active)
	oldHandle := consumerHandle
	if value, err := oldHandle.CallOperation(t.Context(), "value", nil); err != nil || value != "local" {
		t.Fatalf("local provider call: %v %v", value, err)
	}
	if err := m.Remove("local-one"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "consumer", Waiting)
	if oldHandle.Available() {
		t.Fatal("old provider handle survived removal")
	}
	if _, err := oldHandle.CallOperation(t.Context(), "value", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old handle after removal: %v", err)
	}
	if _, ok := m.ServiceStatus("removable"); ok {
		t.Fatal("removed provider remained registered")
	}
	successor := publicDefinition("successor", []string{"removable"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("removable", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "successor", nil },
		})
	})
	register(t, m, successor)
	state(t, m, "consumer", Active)
	if value, err := consumerHandle.CallOperation(t.Context(), "value", nil); err != nil || value != "successor" {
		t.Fatalf("successor provider call: %v %v", value, err)
	}
	if _, err := oldHandle.CallOperation(t.Context(), "value", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old handle reached successor: %v", err)
	}
}
