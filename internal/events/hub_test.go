package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func testHub(t *testing.T) (*Hub, *runtimescope.Scope) {
	t.Helper()
	scope := runtimescope.New(nil, nil, logs.New("fixture", "fixture", 200))
	hub := New(scope)
	t.Cleanup(func() {
		hub.Close()
		scope.Cancel()
		scope.Wait()
	})
	return hub, scope
}

func testRunHub(t *testing.T) (*Hub, *pluginlife.Manager, *runtimescope.Scope) {
	t.Helper()
	scope := runtimescope.New(nil, nil, logs.New("fixture", "fixture", 200))
	hub := New(scope)
	hub.Start()
	m := pluginlife.New(scope.Lifetime(), nil)
	if err := hub.BindLifecycle(m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.Close()
		hub.Close()
		scope.Cancel()
		scope.Wait()
	})
	return hub, m, scope
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for event")
		var zero T
		return zero
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func mustSubscribe(t *testing.T, hub *Hub, owner, name string, handler Handler, prepend bool) Handle {
	t.Helper()
	handle, err := hub.Subscribe(owner, name, handler, prepend)
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

func TestSubscriptionOrderPrependDisposeAndValidation(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var order []string
	add := func(label string, prepend bool) Handle {
		return mustSubscribe(t, hub, "fixture", "order", func(_ context.Context, call *Call) (any, error) {
			if call.Mode != ModeSerial {
				return nil, fmt.Errorf("unexpected mode %q", call.Mode)
			}
			order = append(order, label)
			return nil, nil
		}, prepend)
	}
	a := add("a", false)
	add("b", false)
	p1 := add("p1", true)
	add("p2", true)
	if _, err := hub.Serial(context.Background(), "order"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p2", "p1", "a", "b"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if !a.Active() || !p1.Active() {
		t.Fatal("live handle reported inactive")
	}
	a.Dispose()
	a.Dispose()
	if a.Active() {
		t.Fatal("disposed handle still active")
	}
	order = nil
	if _, err := hub.Serial(context.Background(), "order"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p2", "p1", "b"}; !slices.Equal(order, want) {
		t.Fatalf("order after dispose = %v, want %v", order, want)
	}
	noop := func(context.Context, *Call) (any, error) { return nil, nil }
	for _, tc := range []struct {
		owner, name string
		listener    Handler
	}{
		{"", "valid", noop},
		{"   ", "valid", noop},
		{"owner", "", noop},
		{"owner", "   ", noop},
		{"owner", "bad\nname", noop},
		{"owner", strings.Repeat("x", 257), noop},
		{"owner", "valid", nil},
	} {
		if _, err := hub.Subscribe(tc.owner, tc.name, tc.listener, false); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Subscribe(%q,%q) = %v, want ErrInvalid", tc.owner, tc.name, err)
		}
	}
	if _, err := hub.SubscribeRun(nil, "valid", noop, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil run subscription = %v", err)
	}
	_ = p1
}

func TestStartGatesDispatchAndCloseRevokes(t *testing.T) {
	hub, _ := testHub(t)
	var calls atomic.Int32
	handle := mustSubscribe(t, hub, "fixture", "gated", func(_ context.Context, call *Call) (any, error) {
		calls.Add(1)
		return "value", nil
	}, false)
	ctx := context.Background()
	hub.Emit(ctx, "gated", "payload")
	if value, err := hub.Serial(ctx, "gated", "payload"); err != nil || value != nil {
		t.Fatalf("serial before Start = %v, %v", value, err)
	}
	if values, err := hub.Parallel(ctx, "gated", "payload"); err != nil || values != nil {
		t.Fatalf("parallel before Start = %v, %v", values, err)
	}
	if value, err := hub.Bail(ctx, "gated", "payload"); err != nil || value != nil {
		t.Fatalf("bail before Start = %v, %v", value, err)
	}
	if value, err := hub.Waterfall(ctx, "gated", "payload"); err != nil || value != nil {
		t.Fatalf("waterfall before Start = %v, %v", value, err)
	}
	if calls.Load() != 0 {
		t.Fatal("listener ran before Start")
	}
	hub.Start()
	hub.Start()
	if value, err := hub.Serial(ctx, "gated", "payload"); err != nil || value != "value" {
		t.Fatalf("serial after Start = %v, %v", value, err)
	}
	if calls.Load() != 1 {
		t.Fatal("listener did not run exactly once after Start")
	}
	hub.Close()
	hub.Close()
	if handle.Active() {
		t.Fatal("Close left subscription active")
	}
	hub.Start()
	hub.Emit(ctx, "gated")
	if value, err := hub.Waterfall(ctx, "gated", "payload"); err != nil || value != nil {
		t.Fatalf("waterfall after Close = %v, %v", value, err)
	}
	if calls.Load() != 1 {
		t.Fatal("listener ran after Close")
	}
	if _, err := hub.Subscribe("fixture", "late", func(context.Context, *Call) (any, error) { return nil, nil }, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription after Close = %v", err)
	}
}

func TestScopeCancellationStopsNewDispatch(t *testing.T) {
	hub, scope := testHub(t)
	hub.Start()
	var calls atomic.Int32
	handle := mustSubscribe(t, hub, "fixture", "scope", func(_ context.Context, call *Call) (any, error) {
		calls.Add(1)
		return "value", nil
	}, false)
	scope.Cancel()
	if value, err := hub.Serial(context.Background(), "scope"); err != nil || value != nil {
		t.Fatalf("serial after scope cancel = %v, %v", value, err)
	}
	hub.Emit(context.Background(), "scope")
	if calls.Load() != 0 {
		t.Fatal("listener ran after scope cancellation")
	}
	waitFor(t, "scope cancellation subscription cleanup", func() bool { return !handle.Active() })
	if _, err := hub.Subscribe("fixture", "later", func(context.Context, *Call) (any, error) { return nil, nil }, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription after scope cancel = %v", err)
	}
}

func TestEmitBroadcastDoesNotWaitAndIsolatesFaults(t *testing.T) {
	hub, scope := testHub(t)
	hub.Start()
	fast := make(chan string, 1)
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	panicEntered := make(chan struct{})
	errorEntered := make(chan struct{})
	var slowMode Mode
	var slowArg string
	mustSubscribe(t, hub, "fixture", "notice", func(_ context.Context, call *Call) (any, error) {
		fast <- call.Args[0].(string)
		return nil, nil
	}, false)
	mustSubscribe(t, hub, "fixture", "notice", func(ctx context.Context, call *Call) (any, error) {
		slowMode, slowArg = call.Mode, call.Args[0].(string)
		call.Args[0] = "modified-by-slow"
		close(slowEntered)
		select {
		case <-slowRelease:
		case <-ctx.Done():
		}
		return nil, nil
	}, false)
	mustSubscribe(t, hub, "fixture", "notice", func(context.Context, *Call) (any, error) {
		close(panicEntered)
		panic("secret-panic-token")
	}, false)
	mustSubscribe(t, hub, "fixture", "notice", func(context.Context, *Call) (any, error) {
		close(errorEntered)
		return nil, errors.New("secret-error-token")
	}, false)
	emitDone := make(chan struct{})
	go func() {
		hub.Emit(context.Background(), "notice", "secret-arg-token")
		close(emitDone)
	}()
	receive(t, emitDone)
	if arg := receive(t, fast); arg != "secret-arg-token" {
		t.Fatalf("fast observer arg = %q", arg)
	}
	receive(t, slowEntered)
	receive(t, panicEntered)
	receive(t, errorEntered)
	if slowMode != ModeEmit || slowArg != "secret-arg-token" {
		t.Fatalf("slow observer saw mode=%q arg=%q", slowMode, slowArg)
	}
	var canceledCalls atomic.Int32
	mustSubscribe(t, hub, "fixture", "canceled", func(context.Context, *Call) (any, error) {
		canceledCalls.Add(1)
		return nil, nil
	}, false)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	hub.Emit(canceled, "canceled", "secret-canceled-token")
	close(slowRelease)
	finished := make(chan struct{})
	go func() {
		scope.Wait()
		close(finished)
	}()
	receive(t, finished)
	if canceledCalls.Load() != 0 {
		t.Fatal("emit with canceled context reached observer")
	}
	entries := scope.Log().Snapshot()
	if len(entries) != 2 {
		t.Fatalf("fault log entries = %+v, want exactly panic and error", entries)
	}
	var contents strings.Builder
	for _, entry := range entries {
		contents.WriteString(entry.Content)
		contents.WriteByte('\n')
	}
	logged := contents.String()
	if !strings.Contains(logged, "fixture") || !strings.Contains(logged, "panic") || !strings.Contains(logged, "error") {
		t.Fatalf("missing fault classification: %s", logged)
	}
	for _, secret := range []string{"secret-panic-token", "secret-error-token", "secret-arg-token", "secret-canceled-token"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("secret %q leaked into log: %s", secret, logged)
		}
	}
}

func TestParallelWaitsAllPreservesOrderAndJoinsErrors(t *testing.T) {
	hub, scope := testHub(t)
	hub.Start()
	started := make(chan int, 4)
	hold := make(chan struct{})
	var modes [4]Mode
	mustSubscribe(t, hub, "fixture", "fanout", func(_ context.Context, call *Call) (any, error) {
		modes[0] = call.Mode
		started <- 0
		<-hold
		return "zero", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "fanout", func(_ context.Context, call *Call) (any, error) {
		modes[1] = call.Mode
		started <- 1
		<-hold
		return "one", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "fanout", func(_ context.Context, call *Call) (any, error) {
		modes[2] = call.Mode
		started <- 2
		<-hold
		return nil, errors.New("secret-parallel-error")
	}, false)
	mustSubscribe(t, hub, "fixture", "fanout", func(_ context.Context, call *Call) (any, error) {
		modes[3] = call.Mode
		started <- 3
		<-hold
		panic("secret-parallel-panic")
	}, false)
	type result struct {
		values []any
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		values, err := hub.Parallel(context.Background(), "fanout", "secret-parallel-arg")
		resultCh <- result{values, err}
	}()
	seen := map[int]bool{}
	for range 4 {
		seen[receive(t, started)] = true
	}
	if len(seen) != 4 {
		t.Fatalf("listeners did not start concurrently: %v", seen)
	}
	select {
	case got := <-resultCh:
		t.Fatalf("Parallel returned before listeners finished: %+v", got)
	default:
	}
	close(hold)
	got := receive(t, resultCh)
	if len(got.values) != 4 || got.values[0] != "zero" || got.values[1] != "one" || got.values[2] != nil || got.values[3] != nil {
		t.Fatalf("results = %#v", got.values)
	}
	if !errors.Is(got.err, ErrListenerPanic) || !strings.Contains(got.err.Error(), "secret-parallel-error") {
		t.Fatalf("joined error = %v", got.err)
	}
	if strings.Contains(got.err.Error(), "secret-parallel-panic") {
		t.Fatalf("panic value leaked into returned error: %v", got.err)
	}
	for i, mode := range modes {
		if mode != ModeParallel {
			t.Fatalf("listener %d mode = %q", i, mode)
		}
	}
	entries := scope.Log().Snapshot()
	for _, entry := range entries {
		if strings.Contains(entry.Content, "secret-parallel") {
			t.Fatalf("secret leaked into log: %+v", entry)
		}
	}
	if len(entries) != 2 {
		t.Fatalf("fault entries = %+v, want panic and error", entries)
	}
}

func TestSerialAndBailShortCircuitAndValidResults(t *testing.T) {
	modes := []struct {
		name     string
		mode     Mode
		dispatch func(*Hub, context.Context, string, ...any) (any, error)
	}{
		{"serial", ModeSerial, (*Hub).Serial},
		{"bail", ModeBail, (*Hub).Bail},
	}
	cases := []struct {
		name      string
		values    []any
		stopIndex int
		want      any
	}{
		{"zero stops", []any{nil, false, 0, "tail"}, 2, 0},
		{"empty string stops", []any{nil, false, "", "tail"}, 2, ""},
		{"true stops", []any{false, true, "tail"}, 1, true},
		{"nil and false continue", []any{nil, false, nil}, -1, nil},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			hub, _ := testHub(t)
			hub.Start()
			for ci, tc := range cases {
				event := fmt.Sprintf("valid/%d", ci)
				var calls []int
				var seen []Mode
				for i, value := range tc.values {
					mustSubscribe(t, hub, "fixture", event, func(_ context.Context, call *Call) (any, error) {
						calls = append(calls, i)
						seen = append(seen, call.Mode)
						return value, nil
					}, false)
				}
				got, err := mode.dispatch(hub, context.Background(), event)
				if err != nil {
					t.Fatalf("case %s: %v", tc.name, err)
				}
				if got != tc.want {
					t.Fatalf("case %s: result = %#v, want %#v", tc.name, got, tc.want)
				}
				last := tc.stopIndex
				if last < 0 {
					last = len(tc.values) - 1
				}
				wantCalls := make([]int, last+1)
				for i := range wantCalls {
					wantCalls[i] = i
				}
				if !slices.Equal(calls, wantCalls) {
					t.Fatalf("case %s: calls = %v, want %v", tc.name, calls, wantCalls)
				}
				if len(seen) != len(wantCalls) {
					t.Fatalf("case %s: modes = %v", tc.name, seen)
				}
				for _, m := range seen {
					if m != mode.mode {
						t.Fatalf("case %s: mode = %q, want %q", tc.name, m, mode.mode)
					}
				}
			}
			injected := errors.New("fixture listener error")
			var afterError, afterPanic atomic.Int32
			mustSubscribe(t, hub, "fixture", "error", func(context.Context, *Call) (any, error) {
				return nil, nil
			}, false)
			mustSubscribe(t, hub, "fixture", "error", func(context.Context, *Call) (any, error) {
				return nil, injected
			}, false)
			mustSubscribe(t, hub, "fixture", "error", func(context.Context, *Call) (any, error) {
				afterError.Add(1)
				return "never", nil
			}, false)
			value, err := mode.dispatch(hub, context.Background(), "error")
			if !errors.Is(err, injected) || value != nil || afterError.Load() != 0 {
				t.Fatalf("error propagation: value=%v err=%v calls=%d", value, err, afterError.Load())
			}
			mustSubscribe(t, hub, "fixture", "panic", func(context.Context, *Call) (any, error) {
				panic("fixture panic")
			}, false)
			mustSubscribe(t, hub, "fixture", "panic", func(context.Context, *Call) (any, error) {
				afterPanic.Add(1)
				return "never", nil
			}, false)
			value, err = mode.dispatch(hub, context.Background(), "panic")
			if !errors.Is(err, ErrListenerPanic) || value != nil || afterPanic.Load() != 0 {
				t.Fatalf("panic propagation: value=%v err=%v calls=%d", value, err, afterPanic.Load())
			}
		})
	}
}

func TestWaterfallTransformsReplacesAndShortCircuits(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var order []string
	mustSubscribe(t, hub, "fixture", "flow", func(ctx context.Context, call *Call) (any, error) {
		if call.Mode != ModeWaterfall {
			return nil, fmt.Errorf("unexpected mode %q", call.Mode)
		}
		if call.Args[0] != "initial" {
			return nil, fmt.Errorf("A saw %v", call.Args[0])
		}
		order = append(order, "a-in")
		call.Args[0] = "mutated"
		value, err := call.Next(ctx)
		order = append(order, "a-out")
		if err != nil {
			return nil, err
		}
		if call.Args[0] != "mutated" {
			return nil, fmt.Errorf("downstream mutated upstream args: %v", call.Args[0])
		}
		return "A(" + value.(string) + ")", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "flow", func(ctx context.Context, call *Call) (any, error) {
		order = append(order, "b-in")
		if call.Args[0] != "mutated" {
			return nil, fmt.Errorf("B saw %v", call.Args[0])
		}
		value, err := call.Next(ctx, "replaced")
		if err != nil {
			return nil, err
		}
		if call.Args[0] != "mutated" {
			return nil, fmt.Errorf("replacement mutated caller args: %v", call.Args[0])
		}
		order = append(order, "b-out")
		return "B(" + value.(string) + ")", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "flow", func(_ context.Context, call *Call) (any, error) {
		order = append(order, "c-in")
		if call.Args[0] != "replaced" {
			return nil, fmt.Errorf("C saw %v", call.Args[0])
		}
		call.Args[0] = "inner-changed"
		return "C", nil
	}, false)
	value, err := hub.Waterfall(context.Background(), "flow", "initial")
	if err != nil {
		t.Fatal(err)
	}
	if value != "A(B(C))" {
		t.Fatalf("waterfall result = %#v", value)
	}
	if want := []string{"a-in", "b-in", "c-in", "b-out", "a-out"}; !slices.Equal(order, want) {
		t.Fatalf("waterfall unwind order = %v, want %v", order, want)
	}
	if value, err := hub.Waterfall(context.Background(), "empty", "payload"); err != nil || value != "payload" {
		t.Fatalf("default waterfall = %v, %v", value, err)
	}
	mustSubscribe(t, hub, "fixture", "default", func(ctx context.Context, call *Call) (any, error) {
		call.Args = []any{"first", "second"}
		return call.Next(ctx)
	}, false)
	if value, err := hub.Waterfall(context.Background(), "default"); err != nil || value != "first" {
		t.Fatalf("innermost default result = %v, %v", value, err)
	}
	mustSubscribe(t, hub, "fixture", "stop", func(context.Context, *Call) (any, error) {
		return "blocked", nil
	}, false)
	var downstream atomic.Int32
	mustSubscribe(t, hub, "fixture", "stop", func(context.Context, *Call) (any, error) {
		downstream.Add(1)
		return "downstream", nil
	}, false)
	if value, err := hub.Waterfall(context.Background(), "stop", "payload"); err != nil || value != "blocked" || downstream.Load() != 0 {
		t.Fatalf("short-circuit = %v, %v calls=%d", value, err, downstream.Load())
	}
}

func TestWaterfallNextRetainedRepeatedAndUnavailable(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var secondErr error
	var repeatDownstream atomic.Int32
	mustSubscribe(t, hub, "fixture", "repeat", func(ctx context.Context, call *Call) (any, error) {
		first, err := call.Next(ctx)
		_, secondErr = call.Next(ctx)
		return first, err
	}, false)
	mustSubscribe(t, hub, "fixture", "repeat", func(context.Context, *Call) (any, error) {
		repeatDownstream.Add(1)
		return "down", nil
	}, false)
	value, err := hub.Waterfall(context.Background(), "repeat", "payload")
	if err != nil || value != "down" || !errors.Is(secondErr, ErrNextRepeated) || repeatDownstream.Load() != 1 {
		t.Fatalf("repeated next: value=%v err=%v second=%v calls=%d", value, err, secondErr, repeatDownstream.Load())
	}
	var saved func(context.Context, ...any) (any, error)
	var savedCall *Call
	var retainedDownstream atomic.Int32
	mustSubscribe(t, hub, "fixture", "retained", func(_ context.Context, call *Call) (any, error) {
		saved = call.Next
		savedCall = call
		return "done", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "retained", func(context.Context, *Call) (any, error) {
		retainedDownstream.Add(1)
		return "never", nil
	}, false)
	value, err = hub.Waterfall(context.Background(), "retained", "payload")
	if err != nil || value != "done" || saved == nil || savedCall == nil {
		t.Fatalf("retained setup: value=%v err=%v", value, err)
	}
	if value, err := saved(context.Background()); value != nil || !errors.Is(err, ErrDispatchDone) {
		t.Fatalf("retained next after dispatch = %v, %v", value, err)
	}
	if _, err := saved(context.Background()); !errors.Is(err, ErrNextRepeated) {
		t.Fatalf("retained next second call = %v", err)
	}
	if retainedDownstream.Load() != 0 {
		t.Fatal("retained next replayed downstream listener")
	}
	var empty Call
	if _, err := empty.Next(context.Background()); !errors.Is(err, ErrNextUnavailable) {
		t.Fatalf("Call.Next without chain = %v", err)
	}
	var nilCall *Call
	if _, err := nilCall.Next(context.Background()); !errors.Is(err, ErrNextUnavailable) {
		t.Fatalf("nil Call.Next = %v", err)
	}
}

func TestWaterfallWaitsForInFlightAsyncNext(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	downstreamStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	nextResult := make(chan error, 1)
	type result struct {
		value any
		err   error
	}
	resultCh := make(chan result, 1)
	mustSubscribe(t, hub, "fixture", "async", func(ctx context.Context, call *Call) (any, error) {
		go func() {
			_, err := call.Next(ctx, "async-arg")
			nextResult <- err
		}()
		<-downstreamStarted
		return "outer", nil
	}, false)
	mustSubscribe(t, hub, "fixture", "async", func(ctx context.Context, call *Call) (any, error) {
		close(downstreamStarted)
		// Ignore cancellation so the test proves Waterfall waits for the
		// in-flight next even after the initiating callback returned.
		<-release
		return "async-down", nil
	}, false)
	go func() {
		value, err := hub.Waterfall(context.Background(), "async", "start")
		resultCh <- result{value, err}
	}()
	receive(t, downstreamStarted)
	select {
	case got := <-resultCh:
		t.Fatalf("Waterfall returned before async next completed: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	got := receive(t, resultCh)
	if got.err != nil || got.value != "outer" {
		t.Fatalf("waterfall result = %+v", got)
	}
	if err := receive(t, nextResult); !errors.Is(err, context.Canceled) {
		t.Fatalf("async next error = %v, want cancellation after initiating callback returned", err)
	}
}

type privateContextKey struct{}

func TestDispatchContextDetachesValuesAndPropagatesCancellation(t *testing.T) {
	hub, scope := testHub(t)
	hub.Start()
	base := context.WithValue(runtimescope.WithContext(context.Background(), scope), privateContextKey{}, "secret-context")
	parent, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	parentDeadline, _ := parent.Deadline()
	entered := make(chan struct{})
	result := make(chan error, 1)
	var leaked atomic.Bool
	var deadlineOK atomic.Bool
	mustSubscribe(t, hub, "fixture", "ctx", func(ctx context.Context, call *Call) (any, error) {
		if runtimescope.FromContext(ctx) != nil || ctx.Value(privateContextKey{}) != nil {
			leaked.Store(true)
		}
		if deadline, ok := ctx.Deadline(); ok && !deadline.After(parentDeadline) {
			deadlineOK.Store(true)
		}
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}, false)
	go func() {
		_, err := hub.Serial(parent, "ctx")
		result <- err
	}()
	receive(t, entered)
	if leaked.Load() {
		t.Fatal("listener context inherited host values or scope")
	}
	if !deadlineOK.Load() {
		t.Fatal("listener context lost caller deadline")
	}
	cancel()
	if err := receive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("serial cancellation = %v", err)
	}
	deadlineResult := make(chan error, 1)
	mustSubscribe(t, hub, "fixture", "deadline", func(ctx context.Context, call *Call) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, false)
	go func() {
		timeout, stop := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer stop()
		_, err := hub.Waterfall(timeout, "deadline", "payload")
		deadlineResult <- err
	}()
	if err := receive(t, deadlineResult); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline propagation = %v", err)
	}
	mustSubscribe(t, hub, "fixture", "nextctx", func(ctx context.Context, call *Call) (any, error) {
		return call.Next(context.WithValue(ctx, privateContextKey{}, "leak-next"))
	}, false)
	mustSubscribe(t, hub, "fixture", "nextctx", func(ctx context.Context, call *Call) (any, error) {
		if runtimescope.FromContext(ctx) != nil || ctx.Value(privateContextKey{}) != nil {
			return nil, errors.New("next inherited context values")
		}
		return "clean", nil
	}, false)
	if value, err := hub.Waterfall(context.Background(), "nextctx", "payload"); err != nil || value != "clean" {
		t.Fatalf("next context detachment = %v, %v", value, err)
	}
	var precanceled atomic.Int32
	mustSubscribe(t, hub, "fixture", "precancel", func(context.Context, *Call) (any, error) {
		precanceled.Add(1)
		return nil, nil
	}, false)
	already, stop := context.WithCancel(context.Background())
	stop()
	if value, err := hub.Serial(already, "precancel"); value != nil || !errors.Is(err, context.Canceled) || precanceled.Load() != 0 {
		t.Fatalf("pre-canceled dispatch = %v, %v calls=%d", value, err, precanceled.Load())
	}
}

func TestHubInstancesAreIsolated(t *testing.T) {
	one, _ := testHub(t)
	two, _ := testHub(t)
	one.Start()
	two.Start()
	var callsOne, callsTwo atomic.Int32
	mustSubscribe(t, one, "fixture", "shared", func(context.Context, *Call) (any, error) {
		callsOne.Add(1)
		return "one", nil
	}, false)
	mustSubscribe(t, two, "fixture", "shared", func(context.Context, *Call) (any, error) {
		callsTwo.Add(1)
		return "two", nil
	}, false)
	if value, err := one.Serial(context.Background(), "shared"); err != nil || value != "one" || callsTwo.Load() != 0 {
		t.Fatalf("first hub = %v, %v other calls=%d", value, err, callsTwo.Load())
	}
	if value, err := two.Serial(context.Background(), "shared"); err != nil || value != "two" || callsOne.Load() != 1 {
		t.Fatalf("second hub = %v, %v first calls=%d", value, err, callsOne.Load())
	}
	one.Close()
	if value, err := two.Serial(context.Background(), "shared"); err != nil || value != "two" || callsTwo.Load() != 2 {
		t.Fatalf("second hub after first close = %v, %v calls=%d", value, err, callsTwo.Load())
	}
}

func TestExplicitDisposeAndCloseCancelWithoutWaiting(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	entered := make(chan struct{})
	stopped := make(chan struct{})
	handle := mustSubscribe(t, hub, "fixture", "slow", func(ctx context.Context, call *Call) (any, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}, false)
	result := make(chan error, 1)
	go func() {
		_, err := hub.Serial(context.Background(), "slow")
		result <- err
	}()
	receive(t, entered)
	disposed := make(chan struct{})
	go func() {
		handle.Dispose()
		close(disposed)
	}()
	receive(t, disposed)
	if handle.Active() {
		t.Fatal("disposed handle active")
	}
	receive(t, stopped)
	if err := receive(t, result); err != nil {
		t.Fatalf("revoked callback result = %v", err)
	}
	closeEntered := make(chan struct{})
	closeStopped := make(chan struct{})
	mustSubscribe(t, hub, "fixture", "close-slow", func(ctx context.Context, call *Call) (any, error) {
		close(closeEntered)
		<-ctx.Done()
		close(closeStopped)
		return nil, ctx.Err()
	}, false)
	closeResult := make(chan error, 1)
	go func() {
		_, err := hub.Parallel(context.Background(), "close-slow")
		closeResult <- err
	}()
	receive(t, closeEntered)
	closed := make(chan struct{})
	go func() {
		hub.Close()
		close(closed)
	}()
	receive(t, closed)
	receive(t, closeStopped)
	if err := receive(t, closeResult); err != nil {
		t.Fatalf("parallel after Close = %v", err)
	}
}

func TestHandlerRunsOutsideHubAndGraphLocks(t *testing.T) {
	hub, scope := testHub(t)
	hub.Start()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	mustSubscribe(t, hub, "fixture", "locked", func(ctx context.Context, call *Call) (any, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "ok", nil
	}, false)
	result := make(chan error, 1)
	go func() {
		_, err := hub.Serial(context.Background(), "locked")
		result <- err
	}()
	receive(t, entered)
	subscribeDone := make(chan error, 1)
	go func() {
		_, err := hub.Subscribe("fixture", "other", func(context.Context, *Call) (any, error) { return nil, nil }, false)
		subscribeDone <- err
	}()
	select {
	case err := <-subscribeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("hub lock held across listener execution")
	}
	unblock()
	if err := receive(t, result); err != nil {
		t.Fatal(err)
	}

	m := pluginlife.New(scope.Lifetime(), nil)
	if err := hub.BindLifecycle(m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	graphEntered := make(chan struct{})
	graphRelease := make(chan struct{})
	var graphOnce sync.Once
	graphUnblock := func() { graphOnce.Do(func() { close(graphRelease) }) }
	defer graphUnblock()
	def := pluginlife.Definition{
		ID: "lock-owner", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "graph-locked", func(ctx context.Context, call *Call) (any, error) {
				close(graphEntered)
				select {
				case <-graphRelease:
				case <-ctx.Done():
				}
				return "graph", nil
			}, false)
			return err
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	graphResult := make(chan error, 1)
	go func() {
		_, err := hub.Serial(context.Background(), "graph-locked")
		graphResult <- err
	}()
	receive(t, graphEntered)
	statusDone := make(chan error, 1)
	go func() {
		if _, ok := m.Status("lock-owner"); !ok {
			statusDone <- errors.New("missing plugin status")
			return
		}
		statusDone <- nil
	}()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("manager graph lock held across listener execution")
	}
	graphUnblock()
	if err := receive(t, graphResult); err != nil {
		t.Fatal(err)
	}
	if err := m.Disable("lock-owner"); err != nil {
		t.Fatal(err)
	}
}

func TestSubscribeRunGenerationLifecycleAndReplacement(t *testing.T) {
	hub, m, _ := testRunHub(t)
	calls := make(chan uint64, 16)
	handles := make(chan Handle, 8)
	def := pluginlife.Definition{
		ID: "listener", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			generation := r.Generation
			handle, err := hub.SubscribeRun(r, "generation", func(_ context.Context, call *Call) (any, error) {
				calls <- generation
				return generation, nil
			}, false)
			if err != nil {
				return err
			}
			handles <- handle
			return nil
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	status, ok := m.Status("listener")
	if !ok || status.State != pluginlife.Active {
		t.Fatalf("first activation status = %+v, %t", status, ok)
	}
	gen1 := status.Generation
	h1 := receive(t, handles)
	if !h1.Active() {
		t.Fatal("first subscription inactive")
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != gen1 {
		t.Fatalf("first dispatch = %v, %v", value, err)
	}
	if got := receive(t, calls); got != gen1 {
		t.Fatalf("first listener generation = %d, want %d", got, gen1)
	}
	if err := m.Disable("listener"); err != nil {
		t.Fatal(err)
	}
	if h1.Active() {
		t.Fatal("disable left old subscription active")
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != nil {
		t.Fatalf("dispatch after disable = %v, %v", value, err)
	}
	select {
	case got := <-calls:
		t.Fatalf("disabled listener called for generation %d", got)
	default:
	}
	if err := m.Enable(context.Background(), "listener"); err != nil {
		t.Fatal(err)
	}
	status, _ = m.Status("listener")
	if status.State != pluginlife.Active || status.Generation <= gen1 {
		t.Fatalf("re-enabled status = %+v", status)
	}
	gen2 := status.Generation
	h2 := receive(t, handles)
	if !h2.Active() || h1.Active() {
		t.Fatal("re-enable did not replace subscription exactly once")
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != gen2 {
		t.Fatalf("second dispatch = %v, %v", value, err)
	}
	if got := receive(t, calls); got != gen2 {
		t.Fatalf("second listener generation = %d, want %d", got, gen2)
	}
	candidate, err := m.Prepare(context.Background(), "listener", gen2)
	if err != nil {
		t.Fatal(err)
	}
	gen3 := candidate.Generation
	if gen3 <= gen2 || candidate.Active() {
		t.Fatalf("prepared candidate generation=%d active=%t", gen3, candidate.Active())
	}
	h3 := receive(t, handles)
	if !h3.Active() {
		t.Fatal("candidate subscription should exist privately")
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != gen2 {
		t.Fatalf("dispatch during prepare = %v, %v", value, err)
	}
	if got := receive(t, calls); got != gen2 {
		t.Fatalf("prepared candidate became visible: generation %d", got)
	}
	select {
	case got := <-calls:
		t.Fatalf("prepared candidate replayed dispatch: generation %d", got)
	default:
	}
	if err := candidate.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !candidate.Active() || !h3.Active() || h2.Active() {
		t.Fatalf("commit state candidate=%t new=%t old=%t", candidate.Active(), h3.Active(), h2.Active())
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != gen3 {
		t.Fatalf("dispatch after commit = %v, %v", value, err)
	}
	if got := receive(t, calls); got != gen3 {
		t.Fatalf("replacement listener generation = %d, want %d", got, gen3)
	}
	select {
	case got := <-calls:
		t.Fatalf("replacement dispatch was repeated or old listener ran: generation %d", got)
	default:
	}
	if err := m.Remove("listener"); err != nil {
		t.Fatal(err)
	}
	if h3.Active() {
		t.Fatal("uninstall left subscription active")
	}
	if value, err := hub.Serial(context.Background(), "generation"); err != nil || value != nil {
		t.Fatalf("dispatch after uninstall = %v, %v", value, err)
	}
	select {
	case got := <-calls:
		t.Fatalf("uninstalled listener received generation %d", got)
	default:
	}
}

func TestSubscribeRunHidesUnpublishedAndFailedCandidates(t *testing.T) {
	hub, m, _ := testRunHub(t)
	var calls atomic.Int32
	failedHandles := make(chan Handle, 1)
	injected := errors.New("fixture activation failure")
	failed := pluginlife.Definition{
		ID: "failed", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			handle, err := hub.SubscribeRun(r, "failed-event", func(context.Context, *Call) (any, error) {
				calls.Add(1)
				return "bad", nil
			}, false)
			if err != nil {
				return err
			}
			failedHandles <- handle
			return injected
		},
	}
	if err := m.Register(context.Background(), failed, true); !errors.Is(err, injected) {
		t.Fatalf("failed activation error = %v", err)
	}
	failedHandle := receive(t, failedHandles)
	if failedHandle.Active() {
		t.Fatal("failed candidate left subscription active")
	}
	if value, err := hub.Serial(context.Background(), "failed-event"); err != nil || value != nil || calls.Load() != 0 {
		t.Fatalf("failed candidate dispatch = %v, %v calls=%d", value, err, calls.Load())
	}

	heldRuns := make(chan *pluginlife.Run, 1)
	heldHandles := make(chan Handle, 1)
	held := pluginlife.Definition{
		ID: "held", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			if err := r.Hold(); err != nil {
				return err
			}
			handle, err := hub.SubscribeRun(r, "held-event", func(context.Context, *Call) (any, error) {
				calls.Add(1)
				return "held", nil
			}, false)
			if err != nil {
				return err
			}
			heldRuns <- r
			heldHandles <- handle
			return nil
		},
	}
	if err := m.Register(context.Background(), held, true); err != nil {
		t.Fatal(err)
	}
	run := receive(t, heldRuns)
	heldHandle := receive(t, heldHandles)
	status, ok := m.Status("held")
	if !ok || status.State != pluginlife.Starting {
		t.Fatalf("held status = %+v, %t", status, ok)
	}
	if _, err := hub.SubscribeRun(run, "late-held", func(context.Context, *Call) (any, error) { return nil, nil }, false); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatalf("dynamic subscription to held run = %v", err)
	}
	if value, err := hub.Serial(context.Background(), "held-event"); err != nil || value != nil || calls.Load() != 0 {
		t.Fatalf("held candidate dispatch = %v, %v calls=%d", value, err, calls.Load())
	}
	if err := run.ReleasePending(); err != nil {
		t.Fatal(err)
	}
	if value, err := hub.Serial(context.Background(), "held-event"); err != nil || value != "held" || calls.Load() != 1 {
		t.Fatalf("released candidate dispatch = %v, %v calls=%d", value, err, calls.Load())
	}
	if err := m.Disable("held"); err != nil {
		t.Fatal(err)
	}
	if heldHandle.Active() {
		t.Fatal("held generation disable left subscription active")
	}
	if value, err := hub.Serial(context.Background(), "held-event"); err != nil || value != nil || calls.Load() != 1 {
		t.Fatalf("dispatch after held disable = %v, %v calls=%d", value, err, calls.Load())
	}
}

func TestRevocationDuringDispatchSkipsOldSnapshot(t *testing.T) {
	hub, m, _ := testRunHub(t)
	var serialCalls []string
	first := pluginlife.Definition{
		ID: "first", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "snapshot", func(context.Context, *Call) (any, error) {
				serialCalls = append(serialCalls, "first")
				return nil, m.Disable("later")
			}, false)
			return err
		},
	}
	later := pluginlife.Definition{
		ID: "later", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "snapshot", func(context.Context, *Call) (any, error) {
				serialCalls = append(serialCalls, "later")
				return "later", nil
			}, false)
			return err
		},
	}
	if err := m.Register(context.Background(), first, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(context.Background(), later, true); err != nil {
		t.Fatal(err)
	}
	if value, err := hub.Serial(context.Background(), "snapshot"); err != nil || value != nil {
		t.Fatalf("serial dispatch = %v, %v", value, err)
	}
	if want := []string{"first"}; !slices.Equal(serialCalls, want) {
		t.Fatalf("revoked snapshot listener ran: %v", serialCalls)
	}

	var waterfallCalls []string
	firstWF := pluginlife.Definition{
		ID: "first-wf", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "wf-snapshot", func(ctx context.Context, call *Call) (any, error) {
				waterfallCalls = append(waterfallCalls, "first")
				if err := m.Disable("later-wf"); err != nil {
					return nil, err
				}
				return call.Next(ctx)
			}, false)
			return err
		},
	}
	laterWF := pluginlife.Definition{
		ID: "later-wf", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "wf-snapshot", func(context.Context, *Call) (any, error) {
				waterfallCalls = append(waterfallCalls, "later")
				return "later", nil
			}, false)
			return err
		},
	}
	if err := m.Register(context.Background(), firstWF, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(context.Background(), laterWF, true); err != nil {
		t.Fatal(err)
	}
	if value, err := hub.Waterfall(context.Background(), "wf-snapshot", "payload"); err != nil || value != "payload" {
		t.Fatalf("waterfall dispatch = %v, %v", value, err)
	}
	if want := []string{"first"}; !slices.Equal(waterfallCalls, want) {
		t.Fatalf("revoked waterfall listener ran: %v", waterfallCalls)
	}
}

func TestConcurrentRevocationCleanupBarrier(t *testing.T) {
	hub, m, _ := testRunHub(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	def := pluginlife.Definition{
		ID: "slow", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "slow-work", func(context.Context, *Call) (any, error) {
				close(entered)
				<-release
				return "finished", nil
			}, false)
			return err
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	dispatch := make(chan error, 1)
	go func() {
		_, err := hub.Serial(context.Background(), "slow-work")
		dispatch <- err
	}()
	receive(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- m.Disable("slow") }()
	select {
	case err := <-disabled:
		t.Fatalf("cleanup passed in-flight listener: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	if err := receive(t, dispatch); err != nil {
		t.Fatalf("in-flight dispatch = %v", err)
	}
	if err := receive(t, disabled); err != nil {
		t.Fatalf("disable = %v", err)
	}
	if value, err := hub.Serial(context.Background(), "slow-work"); err != nil || value != nil {
		t.Fatalf("dispatch after revoke = %v, %v", value, err)
	}
}

func TestEmitCleanupWaitsForInFlightObserver(t *testing.T) {
	hub, m, scope := testRunHub(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	def := pluginlife.Definition{
		ID: "emit-owner", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, err := hub.SubscribeRun(r, "emit-work", func(context.Context, *Call) (any, error) {
				close(entered)
				<-release
				close(stopped)
				return "finished", nil
			}, false)
			return err
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	emitDone := make(chan struct{})
	go func() {
		hub.Emit(context.Background(), "emit-work", "payload")
		close(emitDone)
	}()
	receive(t, emitDone)
	receive(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- m.Disable("emit-owner") }()
	select {
	case err := <-disabled:
		t.Fatalf("cleanup passed in-flight emit observer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	receive(t, stopped)
	if err := receive(t, disabled); err != nil {
		t.Fatalf("disable = %v", err)
	}
	drained := make(chan struct{})
	go func() {
		scope.Wait()
		close(drained)
	}()
	receive(t, drained)
}

func TestSubscribeRunDynamicOnActiveGeneration(t *testing.T) {
	hub, m, _ := testRunHub(t)
	var run *pluginlife.Run
	def := pluginlife.Definition{
		ID: "dynamic", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			run = r
			return nil
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	handle, err := hub.SubscribeRun(run, "dynamic-event", func(context.Context, *Call) (any, error) {
		calls.Add(1)
		return "dynamic", nil
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !handle.Active() {
		t.Fatal("dynamic subscription inactive")
	}
	if value, err := hub.Serial(context.Background(), "dynamic-event"); err != nil || value != "dynamic" || calls.Load() != 1 {
		t.Fatalf("dynamic dispatch = %v, %v calls=%d", value, err, calls.Load())
	}
	if err := m.Disable("dynamic"); err != nil {
		t.Fatal(err)
	}
	if value, err := hub.Serial(context.Background(), "dynamic-event"); err != nil || value != nil || calls.Load() != 1 {
		t.Fatalf("dispatch after owner disable = %v, %v calls=%d", value, err, calls.Load())
	}
	waitFor(t, "dynamic subscription disposal", func() bool { return !handle.Active() })
}

func TestListenerFaultDoesNotDisableOwnerPlugin(t *testing.T) {
	hub, m, _ := testRunHub(t)
	handles := make(chan Handle, 8)
	subscribe := func(event string, h Handler) pluginlife.Definition {
		return pluginlife.Definition{
			ID: "owner", Version: "1", Source: pluginlife.Local,
			Activate: func(_ context.Context, r *pluginlife.Run) error {
				handle, err := hub.SubscribeRun(r, event, h, false)
				if err != nil {
					return err
				}
				handles <- handle
				return nil
			},
		}
	}
	panicker := pluginlife.Definition{
		ID: "panicker", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			handle, err := hub.SubscribeRun(r, "fault", func(context.Context, *Call) (any, error) {
				panic("fixture panic token")
			}, false)
			if err != nil {
				return err
			}
			handles <- handle
			return nil
		},
	}
	healthy := subscribe("fault", func(_ context.Context, call *Call) (any, error) {
		return "healthy-fault", nil
	})
	if err := m.Register(context.Background(), panicker, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(context.Background(), healthy, true); err != nil {
		t.Fatal(err)
	}
	values, err := hub.Parallel(context.Background(), "fault")
	if !errors.Is(err, ErrListenerPanic) || len(values) != 2 || values[0] != nil || values[1] != "healthy-fault" {
		t.Fatalf("parallel fault result = %v, %v", values, err)
	}
	for _, id := range []string{"panicker", "owner"} {
		if status, ok := m.Status(id); !ok || status.State != pluginlife.Active {
			t.Fatalf("%s status after listener panic = %+v, %t", id, status, ok)
		}
	}
	if err := m.Disable("panicker"); err != nil {
		t.Fatal(err)
	}
	panickerHandle := receive(t, handles)
	healthyHandle := receive(t, handles)
	if panickerHandle.Active() {
		t.Fatal("disabled panicker subscription still active")
	}
	if value, err := hub.Serial(context.Background(), "fault"); err != nil || value != "healthy-fault" || !healthyHandle.Active() {
		t.Fatalf("healthy dispatch after panicker disable = %v, %v active=%t", value, err, healthyHandle.Active())
	}
}

func TestBroadcastObserversSurviveIndependentMiddlewareShortCircuit(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	observed := make(chan string, 4)
	for _, name := range []string{"memory", "audit"} {
		mustSubscribe(t, hub, "fixture", "broadcast", func(context.Context, *Call) (any, error) {
			observed <- name
			return nil, nil
		}, false)
	}
	mustSubscribe(t, hub, "fixture", "middleware", func(context.Context, *Call) (any, error) {
		return "stopped", nil
	}, false)
	var afterStop atomic.Int32
	mustSubscribe(t, hub, "fixture", "middleware", func(context.Context, *Call) (any, error) {
		afterStop.Add(1)
		return "never", nil
	}, false)
	for _, payload := range []string{"first", "second"} {
		hub.Emit(context.Background(), "broadcast", payload)
		seen := map[string]bool{}
		for range 2 {
			seen[receive(t, observed)] = true
		}
		if !seen["memory"] || !seen["audit"] {
			t.Fatalf("broadcast observers after %s = %v", payload, seen)
		}
		value, err := hub.Waterfall(context.Background(), "middleware", "payload")
		if err != nil || value != "stopped" || afterStop.Load() != 0 {
			t.Fatalf("independent middleware chain = %v, %v stopped=%d", value, err, afterStop.Load())
		}
	}
}

func TestPluginFailureRevokesSubscription(t *testing.T) {
	hub, m, _ := testRunHub(t)
	injected := errors.New("fixture worker failure")
	failNow := make(chan struct{})
	var calls atomic.Int32
	handles := make(chan Handle, 1)
	def := pluginlife.Definition{
		ID: "failing", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			handle, err := hub.SubscribeRun(r, "failure-event", func(context.Context, *Call) (any, error) {
				calls.Add(1)
				return "alive", nil
			}, false)
			if err != nil {
				return err
			}
			handles <- handle
			return r.Go(func(ctx context.Context) error {
				select {
				case <-failNow:
					return injected
				case <-ctx.Done():
					return nil
				}
			})
		},
	}
	if err := m.Register(context.Background(), def, true); err != nil {
		t.Fatal(err)
	}
	handle := receive(t, handles)
	if value, err := hub.Serial(context.Background(), "failure-event"); err != nil || value != "alive" || calls.Load() != 1 {
		t.Fatalf("dispatch before failure = %v, %v calls=%d", value, err, calls.Load())
	}
	close(failNow)
	waitFor(t, "failing plugin cleanup", func() bool {
		status, ok := m.Status("failing")
		return ok && status.State == pluginlife.Failed && !handle.Active()
	})
	if value, err := hub.Serial(context.Background(), "failure-event"); err != nil || value != nil || calls.Load() != 1 {
		t.Fatalf("dispatch after failure = %v, %v calls=%d", value, err, calls.Load())
	}
}
