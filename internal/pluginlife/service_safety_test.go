package pluginlife

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicServiceCycleResolvesLiveProviderAfterDisable(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	original := Definition{
		ID: "original", Version: "1", Source: Native,
		ProvidesServices: []string{"alpha-service"}, RequiresServices: []string{"beta-service"},
		Activate: func(_ context.Context, r *Run) error {
			return r.ProvideService("alpha-service", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "original", nil },
			})
		},
	}
	register(t, m, original)
	state(t, m, "original", Waiting)
	if err := m.Disable("original"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "original", Disabled)

	replacement := publicDefinition("replacement", []string{"alpha-service"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("alpha-service", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "replacement", nil },
		})
	})
	register(t, m, replacement)
	replacementStatus := state(t, m, "replacement", Active)

	var handle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native,
		ProvidesServices: []string{"beta-service"}, RequiresServices: []string{"alpha-service"},
		Activate: func(_ context.Context, r *Run) error {
			handle = r.ServiceByName("alpha-service")
			return r.ProvideService("beta-service", map[string]Handler{
				"value": func(context.Context, any) (any, error) { return "consumer", nil },
			})
		},
	}
	if err := m.Register(t.Context(), consumer, true); err != nil {
		t.Fatalf("resolved provider edge rejected: %v", err)
	}
	state(t, m, "consumer", Active)
	if value, err := handle.CallOperation(t.Context(), "value", nil); err != nil || value != "replacement" {
		t.Fatalf("consumer bound stale provider: %v %v", value, err)
	}
	if status, ok := m.ServiceStatus("alpha-service"); !ok || status.ProviderID != "replacement" ||
		status.Generation != replacementStatus.Generation {
		t.Fatalf("unexpected actual provider: %+v %t", status, ok)
	}
}

func TestPublicServiceEnableRechecksCycleAfterProviderSwitch(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	parked := publicDefinition("parked", []string{"service-a"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("service-a", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "parked", nil },
		})
	})
	parked.RequiresServices = []string{"service-b"}
	if err := m.Register(t.Context(), parked, false); err != nil {
		t.Fatal(err)
	}
	holder := publicDefinition("holder", []string{"service-b"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("service-b", map[string]Handler{
			"value": func(context.Context, any) (any, error) { return "holder", nil },
		})
	})
	holder.RequiresServices = []string{"service-a"}
	register(t, m, holder)
	state(t, m, "holder", Waiting)

	err := m.Enable(t.Context(), "parked")
	if !errors.Is(err, ErrCycle) {
		t.Fatalf("enable did not recheck resolve cycle: %v", err)
	}
	state(t, m, "parked", Disabled)
	state(t, m, "holder", Waiting)
}

func TestPublicServiceContextDetachedKeepsCancellationAndDeadline(t *testing.T) {
	type privateKey struct{}
	m := New(t.Context(), nil)
	defer m.Close()
	entered := make(chan struct{})
	var handle Service
	consumer := Definition{
		ID: "consumer", Version: "1", Source: Native, RequiresServices: []string{"context-ops"},
		Activate: func(_ context.Context, r *Run) error {
			handle = r.ServiceByName("context-ops")
			return nil
		},
	}
	register(t, m, consumer)
	provider := publicDefinition("provider", []string{"context-ops"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("context-ops", map[string]Handler{
			"wait": func(ctx context.Context, _ any) (any, error) {
				if ctx.Value(privateKey{}) != nil {
					return nil, errors.New("host context value crossed plugin boundary")
				}
				if _, ok := ctx.Deadline(); !ok {
					return nil, errors.New("request deadline was dropped")
				}
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
	})
	register(t, m, provider)

	parent, cancel := context.WithTimeout(context.WithValue(t.Context(), privateKey{}, "host-secret"), time.Second)
	result := make(chan error, 1)
	go func() {
		_, err := handle.CallOperation(parent, "wait", nil)
		result <- err
	}()
	receive(t, entered)
	cancel()
	if err := receive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation not propagated: %v", err)
	}
}

func TestPublicServiceHeldConsumerCannotExecute(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var calls atomic.Int32
	provider := publicDefinition("provider", []string{"held-service"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("held-service", map[string]Handler{
			"run": func(context.Context, any) (any, error) {
				calls.Add(1)
				return "executed", nil
			},
		})
	})
	register(t, m, provider)
	var held *Run
	var handle Service
	consumer := Definition{
		ID: "held-consumer", Version: "1", Source: Native, RequiresServices: []string{"held-service"},
		Activate: func(_ context.Context, r *Run) error {
			held = r
			handle = r.ServiceByName("held-service")
			return r.Hold()
		},
	}
	register(t, m, consumer)
	state(t, m, "held-consumer", Starting)
	if _, err := handle.CallOperation(t.Context(), "run", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("held consumer executed public service: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("held consumer reached provider %d times", calls.Load())
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	state(t, m, "held-consumer", Active)
	if value, err := handle.CallOperation(t.Context(), "run", nil); err != nil || value != "executed" || calls.Load() != 1 {
		t.Fatalf("released consumer could not execute: %v %v calls=%d", value, err, calls.Load())
	}
}

func TestPublicServiceHeldConsumerDeniedDuringActivation(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var calls atomic.Int32
	provider := publicDefinition("provider", []string{"held-activation-service"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("held-activation-service", map[string]Handler{
			"run": func(context.Context, any) (any, error) {
				calls.Add(1)
				return "executed", nil
			},
		})
	})
	register(t, m, provider)
	var held *Run
	var handle Service
	var duringErr error
	consumer := Definition{
		ID: "held-activation-consumer", Version: "1", Source: Native, RequiresServices: []string{"held-activation-service"},
		Activate: func(ctx context.Context, r *Run) error {
			held = r
			handle = r.ServiceByName("held-activation-service")
			if err := r.Hold(); err != nil {
				return err
			}
			_, duringErr = handle.CallOperation(ctx, "run", nil)
			return nil
		},
	}
	register(t, m, consumer)
	state(t, m, "held-activation-consumer", Starting)
	if !errors.Is(duringErr, ErrRetired) {
		t.Fatalf("held consumer call between Hold and activation return: %v", duringErr)
	}
	if calls.Load() != 0 {
		t.Fatalf("held activation reached provider %d times", calls.Load())
	}
	if _, err := handle.CallOperation(t.Context(), "run", nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("held consumer executed public service after activation: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("held consumer reached provider %d times", calls.Load())
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	state(t, m, "held-activation-consumer", Active)
	if value, err := handle.CallOperation(t.Context(), "run", nil); err != nil || value != "executed" || calls.Load() != 1 {
		t.Fatalf("released consumer could not execute: %v %v calls=%d", value, err, calls.Load())
	}
}

func TestStagePreparedCancelsOnProviderDisable(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	provider := publicDefinition("provider", []string{"prepared-service"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("prepared-service", map[string]Handler{
			"op": func(context.Context, any) (any, error) { return true, nil },
		})
	})
	register(t, m, provider)
	entered, stop := make(chan struct{}), make(chan struct{})
	registered := make(chan error, 1)
	go func() {
		registered <- m.Register(t.Context(), Definition{
			ID: "prepared-consumer", Version: "1", Source: Native, RequiresServices: []string{"prepared-service"},
			Activate: func(_ context.Context, r *Run) error {
				return r.StagePrepared(func(ctx context.Context, _ *Run) (func(), func(context.Context, *Run) error, error) {
					close(entered)
					select {
					case <-ctx.Done():
					case <-stop:
					}
					return nil, nil, ctx.Err()
				}, nil)
			},
		}, true)
	}()
	receive(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- m.Disable("provider") }()
	select {
	case err := <-disabled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(stop)
		t.Fatal("disable wedged behind canceled prepare context")
	}
	if err := receive(t, registered); err == nil {
		t.Fatal("revoked candidate registration succeeded")
	}
	state(t, m, "provider", Disabled)
	if status, ok := m.Status("prepared-consumer"); !ok || status.State == Active || status.State == Starting {
		t.Fatalf("revoked candidate remained live: %+v %t", status, ok)
	}
}

func TestStagePreparedHonorsCallerCancellation(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	provider := publicDefinition("provider", []string{"caller-service"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("caller-service", map[string]Handler{
			"op": func(context.Context, any) (any, error) { return true, nil },
		})
	})
	register(t, m, provider)
	entered := make(chan struct{})
	parent, cancel := context.WithCancel(t.Context())
	registered := make(chan error, 1)
	go func() {
		registered <- m.Register(parent, Definition{
			ID: "caller-consumer", Version: "1", Source: Native, RequiresServices: []string{"caller-service"},
			Activate: func(_ context.Context, r *Run) error {
				return r.StagePrepared(func(ctx context.Context, _ *Run) (func(), func(context.Context, *Run) error, error) {
					close(entered)
					<-ctx.Done()
					return nil, nil, ctx.Err()
				}, nil)
			},
		}, true)
	}()
	receive(t, entered)
	cancel()
	if err := receive(t, registered); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation did not stop prepare: %v", err)
	}
	state(t, m, "provider", Active)
	if status, ok := m.Status("caller-consumer"); !ok || status.State == Active {
		t.Fatalf("canceled candidate committed: %+v %t", status, ok)
	}
}

func TestPublicServiceContextPreservesDeadlineExceeded(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var handle Service
	consumer := Definition{
		ID: "deadline-consumer", Version: "1", Source: Native, RequiresServices: []string{"deadline-ops"},
		Activate: func(_ context.Context, r *Run) error {
			handle = r.ServiceByName("deadline-ops")
			return nil
		},
	}
	register(t, m, consumer)
	provider := publicDefinition("deadline-provider", []string{"deadline-ops"}, func(_ context.Context, r *Run) error {
		return r.ProvideService("deadline-ops", map[string]Handler{
			"wait": func(ctx context.Context, _ any) (any, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
	})
	register(t, m, provider)
	parent, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err := handle.CallOperation(parent, "wait", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline cause not preserved: %v", err)
	}
}
