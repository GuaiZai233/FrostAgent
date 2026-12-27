package pluginlife

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestIntentPersisterOnlyNativeAndFailureKeepsState(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	var mu sync.Mutex
	var calls []string
	persistErr := errors.New("fixture persistence failure")
	fail := false
	m.SetIntentPersister(func(ctx context.Context, id string, enabled bool) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		statusDone := make(chan struct{})
		go func() {
			_, _ = m.Status(id)
			close(statusDone)
		}()
		select {
		case <-statusDone:
		case <-time.After(time.Second):
			return errors.New("graph mutex held during persistence")
		}
		mu.Lock()
		calls = append(calls, id+":"+map[bool]string{true: "enable", false: "disable"}[enabled])
		shouldFail := fail
		mu.Unlock()
		if shouldFail {
			return persistErr
		}
		return nil
	})
	register(t, m, fixture("native-intent", export))
	local := fixture("local-intent", export)
	local.Source = Local
	register(t, m, local)
	bundled := fixture("bundled-intent", export)
	bundled.Source = Bundled
	register(t, m, bundled)

	for _, id := range []string{"local-intent", "bundled-intent"} {
		if err := m.Disable(id); err != nil {
			t.Fatal(err)
		}
		if err := m.Enable(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Fatalf("non-native toggles invoked persister: %v", calls)
	}
	mu.Unlock()
	// RemoveDeferred + same-ID Register remains a non-native operation and must
	// never invoke the native persistence callback.
	cleanup, err := m.RemoveDeferred("local-intent")
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	register(t, m, local)
	if err := m.Disable("local-intent"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(t.Context(), "local-intent"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Fatalf("non-native remove/register invoked persister: %v", calls)
	}
	mu.Unlock()

	if err := m.Disable("native-intent"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "native-intent", Disabled)
	if err := m.Enable(t.Context(), "native-intent"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "native-intent", Active)
	wantCalls := []string{"native-intent:disable", "native-intent:enable"}

	mu.Lock()
	fail = true
	mu.Unlock()
	if err := m.Disable("native-intent"); !errors.Is(err, persistErr) {
		t.Fatalf("failed disable persistence = %v", err)
	}
	state(t, m, "native-intent", Active)
	if err := m.Enable(t.Context(), "native-intent"); !errors.Is(err, persistErr) {
		t.Fatalf("failed enable persistence on active slot = %v", err)
	}
	state(t, m, "native-intent", Active)

	mu.Lock()
	fail = false
	mu.Unlock()
	if err := m.Disable("native-intent"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if err := m.Enable(t.Context(), "native-intent"); !errors.Is(err, persistErr) {
		t.Fatalf("failed enable persistence = %v", err)
	}
	state(t, m, "native-intent", Disabled)
	mu.Lock()
	fail = false
	mu.Unlock()
	if err := m.Enable(t.Context(), "native-intent"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "native-intent", Active)
	mu.Lock()
	got := append([]string(nil), calls...)
	mu.Unlock()
	wantCalls = append(wantCalls, "native-intent:disable", "native-intent:enable", "native-intent:disable", "native-intent:enable", "native-intent:enable")
	if len(got) != len(wantCalls) {
		t.Fatalf("persister calls = %v, want %v", got, wantCalls)
	}
	for i := range wantCalls {
		if got[i] != wantCalls[i] {
			t.Fatalf("persister calls = %v, want %v", got, wantCalls)
		}
	}
}

func TestIntentPersisterAbsentUsesAtomicOriginalPath(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	local := fixture("local-no-persister", export)
	local.Source = Local
	register(t, m, local)
	if err := m.Disable("local-no-persister"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "local-no-persister", Disabled)
	if err := m.Enable(t.Context(), "local-no-persister"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "local-no-persister", Active)
	// Native slot without any host persister must keep the same atomic path.
	register(t, m, fixture("native-no-persister", export))
	if err := m.Disable("native-no-persister"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(t.Context(), "native-no-persister"); err != nil {
		t.Fatal(err)
	}
	state(t, m, "native-no-persister", Active)
}
