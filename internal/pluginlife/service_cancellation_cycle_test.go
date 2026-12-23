package pluginlife

import (
	"context"
	"errors"
	"testing"
)

func TestPublicServiceCallerCancellationRejectsLateResult(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var handle Service
	var cancel context.CancelFunc
	provider := Definition{
		ID: "late-provider", Version: "1", Source: Native, ProvidesServices: []string{"late-ops"},
		Activate: func(_ context.Context, r *Run) error {
			return r.ProvideService("late-ops", map[string]Handler{
				"return": func(context.Context, any) (any, error) {
					cancel()
					return "late-value", nil
				},
			})
		},
	}
	consumer := Definition{
		ID: "late-consumer", Version: "1", Source: Native, RequiresServices: []string{"late-ops"},
		Activate: func(_ context.Context, r *Run) error {
			handle = r.ServiceByName("late-ops")
			return nil
		},
	}
	register(t, m, consumer)
	register(t, m, provider)
	for range 20 {
		parent, stop := context.WithCancel(t.Context())
		cancel = stop
		value, err := handle.CallOperation(parent, "return", nil)
		stop()
		if !errors.Is(err, context.Canceled) || value != nil {
			t.Fatalf("late result returned after caller cancellation: value=%v err=%v", value, err)
		}
	}
}

func TestRetiredProviderWaitingCycleIsDiagnosedAndRecoverable(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	define := func(id, provides string, requires ...string) Definition {
		return Definition{
			ID: id, Version: "1", Source: Native,
			ProvidesServices: []string{provides}, RequiresServices: requires,
			Activate: func(_ context.Context, r *Run) error {
				return r.ProvideService(provides, map[string]Handler{
					"value": func(context.Context, any) (any, error) { return id, nil },
				})
			},
		}
	}
	register(t, m, define("cycle-p", "cycle-a"))
	register(t, m, define("cycle-b", "cycle-b", "cycle-a"))
	register(t, m, define("cycle-pending", "cycle-a", "cycle-b", "cycle-x"))
	if err := m.Disable("cycle-p"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"cycle-b", "cycle-pending"} {
		status, ok := m.Status(id)
		if !ok || status.State != Waiting || !errors.Is(status.Err, ErrCycle) {
			t.Fatalf("cycle participant %s status = %+v, %t", id, status, ok)
		}
		var cycle *CycleError
		if !errors.As(status.Err, &cycle) || len(cycle.Path) != 3 || cycle.Path[0] != id || cycle.Path[len(cycle.Path)-1] != id {
			t.Fatalf("cycle participant %s diagnosis = %+v", id, status.Err)
		}
	}
	// A downstream waiting for a service supplied by a cycle participant is
	// not itself cyclic and must be accepted.
	if err := m.Register(t.Context(), define("cycle-downstream", "cycle-output", "cycle-a"), true); err != nil {
		t.Fatalf("unrelated downstream rejected: %v", err)
	}
	if status, ok := m.Status("cycle-downstream"); !ok || status.State != Waiting || status.Err != nil {
		t.Fatalf("downstream status = %+v, %t", status, ok)
	}
	register(t, m, define("cycle-extra", "cycle-x"))
	if err := m.Disable("cycle-pending"); err != nil {
		t.Fatal(err)
	}
	if status, ok := m.Status("cycle-b"); !ok || status.State != Waiting || status.Err != nil {
		t.Fatalf("cycle diagnosis did not clear: %+v, %t", status, ok)
	}
	register(t, m, define("cycle-replacement", "cycle-a"))
	for _, id := range []string{"cycle-replacement", "cycle-b", "cycle-downstream"} {
		status, ok := m.Status(id)
		if !ok || status.State != Active || status.Err != nil {
			t.Fatalf("recovered participant %s status = %+v, %t", id, status, ok)
		}
	}
}
