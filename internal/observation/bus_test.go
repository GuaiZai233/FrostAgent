package observation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func testBus(t *testing.T) (*Bus, *runtimescope.Scope) {
	t.Helper()
	scope := runtimescope.New(nil, nil, logs.New("fixture", "fixture", 100))
	scope.SetInstanceID("fixture")
	b := New(scope)
	t.Cleanup(func() { b.Close(); scope.Cancel(); scope.Wait() })
	return b, scope
}

func subscribe(t *testing.T, f Feed, fn Handler) Handle {
	t.Helper()
	h, err := f.Subscribe(fn)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for observer")
		var zero T
		return zero
	}
}

func TestSlowObserverDropsNewestWithoutBlockingOthers(t *testing.T) {
	b, scope := testBus(t)
	f := b.ForOwner("fixture-module")
	slow := make(chan Event, queueSize+1)
	fast := make(chan Event, 1)
	release := make(chan struct{})
	h := subscribe(t, f, func(ctx context.Context, e Event) error {
		if runtimescope.FromContext(ctx) != nil {
			t.Error("observer inherited host context")
		}
		slow <- e
		e.Owner = "modified"
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	subscribe(t, f, func(_ context.Context, e Event) error { fast <- e; return nil })
	b.Publisher().StartRun() // not published yet
	scope.Wait()
	b.Start()
	b.Start()
	r := b.Publisher().StartRun()
	first := receive(t, slow)
	if first != receive(t, fast) || first.Type != RunStarted || first.Owner != "host.agent" || first.RequestID != r.id || first.InstanceID != "fixture" || first.TimestampMS == 0 || first.SchemaVersion != 1 {
		t.Fatalf("bad or shared event: %+v", first)
	}
	seen := map[string]bool{first.ID: true}
	var offered []Event
	for range queueSize + 2 {
		r.Sent()
		e := receive(t, fast)
		if e.ID == "" || seen[e.ID] || e.RequestID != first.RequestID || e.Type != MessageSent {
			t.Fatalf("invalid event %+v", e)
		}
		seen[e.ID] = true
		offered = append(offered, e)
	}
	if h.Dropped() != 2 {
		t.Fatalf("dropped = %d", h.Dropped())
	}
	close(release)
	for _, want := range offered[:queueSize] {
		if got := receive(t, slow); got != want {
			t.Fatalf("out of order: %+v want %+v", got, want)
		}
	}
}

func TestDuplicateConsumptionAndSanitizedFaults(t *testing.T) {
	b, scope := testBus(t)
	got := make(chan Kind, 8)
	h := subscribe(t, b.ForOwner("fixture-module"), func(_ context.Context, e Event) error {
		got <- e.Type
		switch e.Type {
		case RunStarted:
			return errors.New("secret-error")
		case ToolInvoked:
			panic("secret-panic")
		}
		return nil
	})
	// Inject redeliveries behind the private enqueue boundary. No public
	// subscriber can submit an Event, even with a genuine prior ID.
	for n, kind := range []Kind{RunStarted, ToolInvoked, ToolCompleted, RunCompleted} {
		item := delivery{sequence: uint64(n + 1), event: Event{ID: string(kind), Type: kind}}
		h.sub.queue <- item
		h.sub.queue <- item
	}
	b.Start()
	for _, kind := range []Kind{RunStarted, ToolInvoked, ToolCompleted, RunCompleted} {
		if next := receive(t, got); next != kind {
			t.Fatalf("got %s, want %s", next, kind)
		}
	}
	b.Close()
	scope.Wait()
	entries := scope.Log().Snapshot()
	if len(got) != 0 || len(entries) != 2 {
		t.Fatalf("duplicate or missing fault: events=%d entries=%+v", len(got), entries)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Content, "secret") || !strings.Contains(entry.Content, "fixture-module") {
			t.Fatalf("unsafe diagnostic: %+v", entry)
		}
	}
}

func TestSelfDisposeReentrantAndExact(t *testing.T) {
	b, scope := testBus(t)
	f := b.ForOwner("same-owner")
	if _, err := b.ForOwner("").Subscribe(func(context.Context, Event) error { return nil }); err == nil {
		t.Fatal("unowned observer")
	}
	var h Handle
	var calls atomic.Int32
	got := make(chan Kind, 4)
	h = subscribe(t, f, func(ctx context.Context, e Event) error {
		calls.Add(1)
		b.Publisher().StartRun() // queue another before self-disposal
		h.Dispose()
		if ctx.Err() == nil {
			t.Error("self-disposal did not cancel callback")
		}
		if _, err := f.Subscribe(func(_ context.Context, e Event) error { got <- e.Type; return nil }); err != nil {
			t.Error(err)
		}
		h.Dispose()
		b.Publisher().StartRun()
		return nil
	})
	b.Start()
	b.Publisher().StartRun()
	if receive(t, got) != RunStarted {
		t.Fatal("replacement did not receive event")
	}
	b.Close()
	scope.Wait()
	if calls.Load() != 1 {
		t.Fatal("revoked observer consumed queued event")
	}
}

func TestScopeCancelAloneDrainsObservers(t *testing.T) {
	b, scope := testBus(t)
	f := b.ForOwner("fixture")
	active := make(chan struct{})
	idle := make(chan context.Context, 1)
	subscribe(t, f, func(ctx context.Context, _ Event) error {
		close(active)
		<-ctx.Done()
		return nil
	})
	subscribe(t, f, func(ctx context.Context, _ Event) error {
		idle <- ctx
		return nil
	})
	b.Start()
	b.Publisher().StartRun()
	receive(t, active)
	retained := receive(t, idle)
	if runtimescope.FromContext(retained) != nil || retained.Err() != nil {
		t.Fatal("observer inherited scope access or premature cancellation")
	}
	// A storage failure cancels the scope without first calling Runtime.Stop.
	// Neither an active callback nor a previously returned one can depend on
	// Bus.Close, which is deliberately deferred to cleanup here.
	scope.Cancel()
	drained := make(chan struct{})
	go func() { scope.Wait(); close(drained) }()
	receive(t, drained)
	if retained.Err() == nil || b.workers != 0 || len(b.subs) != 0 {
		t.Fatal("scope cancellation left an observer or its context alive")
	}
}

func TestConcurrentCloseAndAdmission(t *testing.T) {
	b, scope := testBus(t)
	f := b.ForOwner("module")
	entered := make(chan struct{})
	subscribe(t, f, func(ctx context.Context, _ Event) error {
		close(entered)
		<-ctx.Done()
		return nil
	})
	b.Start()
	r := b.Publisher().StartRun()
	receive(t, entered)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 100 {
				h, _ := f.Subscribe(func(context.Context, Event) error { return nil })
				r.Sent()
				h.Dispose()
			}
		})
		wg.Go(func() { b.Start(); b.Close(); scope.Cancel() })
	}
	wg.Wait()
	scope.Wait()
	if _, err := f.Subscribe(func(context.Context, Event) error { return nil }); !errors.Is(err, context.Canceled) || b.workers != 0 || len(b.subs) != 0 {
		t.Fatalf("admission after close: %v", err)
	}
}
