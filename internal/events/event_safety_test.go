package events

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

type eventPayloadNode struct {
	Name string
	Data []byte
	Next *eventPayloadNode
}

func TestEventRejectsForeignLifecycleGeneration(t *testing.T) {
	hub, _, _ := testRunHub(t)
	other := pluginlife.New(t.Context(), nil)
	defer other.Close()
	var subscribeErr error
	var calls atomic.Int32
	err := other.Register(t.Context(), pluginlife.Definition{
		ID: "foreign-listener", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, subscribeErr = hub.SubscribeRun(r, "foreign-event", func(context.Context, *Call) (any, error) {
				calls.Add(1)
				return "leak", nil
			}, false)
			return subscribeErr
		},
	}, true)
	if !errors.Is(err, pluginlife.ErrConflict) || !errors.Is(subscribeErr, pluginlife.ErrConflict) {
		t.Fatalf("foreign lifecycle subscription accepted: register=%v subscribe=%v", err, subscribeErr)
	}
	if value, dispatchErr := hub.Serial(t.Context(), "foreign-event"); dispatchErr != nil || value != nil || calls.Load() != 0 {
		t.Fatalf("foreign event delivered: value=%v err=%v calls=%d", value, dispatchErr, calls.Load())
	}
}

func TestMiddlewareNextCopySharesSingleUseControl(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var downstream atomic.Int32
	var repeatErr error
	mustSubscribe(t, hub, "upper", "copy-control", func(ctx context.Context, call *Call) (any, error) {
		copied := *call
		value, err := call.Next(ctx)
		_, repeatErr = copied.Next(ctx)
		return value, err
	}, false)
	mustSubscribe(t, hub, "lower", "copy-control", func(context.Context, *Call) (any, error) {
		downstream.Add(1)
		return "downstream", nil
	}, false)
	value, err := hub.Waterfall(t.Context(), "copy-control", "payload")
	if err != nil || value != "downstream" || downstream.Load() != 1 || !errors.Is(repeatErr, ErrNextRepeated) {
		t.Fatalf("copied Call replayed middleware: value=%v err=%v repeat=%v calls=%d", value, err, repeatErr, downstream.Load())
	}
}

func TestMiddlewarePanicAfterDisposeIsNotReplayed(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var count atomic.Int32
	var handle Handle
	handle = mustSubscribe(t, hub, "upper", "panic-dispose", func(ctx context.Context, call *Call) (any, error) {
		if _, err := call.Next(ctx); err != nil {
			return nil, err
		}
		handle.Dispose()
		panic("fixture middleware panic")
	}, false)
	mustSubscribe(t, hub, "lower", "panic-dispose", func(context.Context, *Call) (any, error) {
		count.Add(1)
		return nil, nil
	}, false)
	value, err := hub.Waterfall(t.Context(), "panic-dispose")
	if !errors.Is(err, ErrListenerPanic) || value != nil || count.Load() != 1 {
		t.Fatalf("dispose after Next replayed or hid panic: value=%v err=%v calls=%d", value, err, count.Load())
	}
}

func TestMiddlewareNextObservesCallerCancellationSynchronously(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var cancel context.CancelFunc
	var downstream atomic.Int32
	mustSubscribe(t, hub, "upper", "root-cancel", func(ctx context.Context, call *Call) (any, error) {
		cancel()
		return call.Next(ctx)
	}, false)
	mustSubscribe(t, hub, "lower", "root-cancel", func(context.Context, *Call) (any, error) {
		downstream.Add(1)
		return "unexpected", nil
	}, false)
	for range 20 {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		cancel = stop
		value, err := hub.Waterfall(ctx, "root-cancel", "payload")
		stop()
		if value != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waterfall accepted result: value=%v err=%v", value, err)
		}
	}
	if downstream.Load() != 0 {
		t.Fatalf("canceled caller started downstream %d times", downstream.Load())
	}
}

func TestMiddlewareNextCannotDetachDownstreamFromRevocation(t *testing.T) {
	hub, m, _ := testRunHub(t)
	entered := make(chan struct{})
	stop := make(chan struct{})
	var stopOnce sync.Once
	unblock := func() { stopOnce.Do(func() { close(stop) }) }
	defer unblock()
	err := m.Register(t.Context(), pluginlife.Definition{
		ID: "next-owner", Version: "1", Source: pluginlife.Local,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			_, subscribeErr := hub.SubscribeRun(r, "next-revoke", func(_ context.Context, call *Call) (any, error) {
				return call.Next(context.Background())
			}, false)
			return subscribeErr
		},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	mustSubscribe(t, hub, "lower", "next-revoke", func(ctx context.Context, _ *Call) (any, error) {
		close(entered)
		select {
		case <-ctx.Done():
		case <-stop:
		}
		return nil, nil
	}, false)
	finished := make(chan struct{})
	go func() {
		_, _ = hub.Waterfall(t.Context(), "next-revoke")
		close(finished)
	}()
	receive(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- m.Disable("next-owner") }()
	select {
	case <-disabled:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("Disable deadlocked while downstream waited for Next cancellation")
	}
	// The lower listener observes cancellation through Next and returns.
	receive(t, finished)
}

func TestEventPayloadIsolatedBetweenListenersAndPublisher(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	publisher := map[string]any{
		"key":    "before",
		"nested": map[string]any{"count": 1},
		"bytes":  []byte{1, 2, 3},
	}
	var readerKey any
	var readerCount any
	mustSubscribe(t, hub, "writer", "payload", func(_ context.Context, call *Call) (any, error) {
		root := call.Args[0].(map[string]any)
		root["key"] = "changed"
		root["nested"].(map[string]any)["count"] = 9
		root["bytes"].([]byte)[0] = 7
		return nil, nil
	}, false)
	mustSubscribe(t, hub, "reader", "payload", func(_ context.Context, call *Call) (any, error) {
		root := call.Args[0].(map[string]any)
		readerKey = root["key"]
		readerCount = root["nested"].(map[string]any)["count"]
		if root["bytes"].([]byte)[0] != 1 {
			return nil, errors.New("byte slice shared between listeners")
		}
		return nil, nil
	}, false)
	if _, err := hub.Serial(t.Context(), "payload", publisher); err != nil {
		t.Fatal(err)
	}
	if readerKey != "before" || readerCount != 1 ||
		publisher["key"] != "before" || publisher["nested"].(map[string]any)["count"] != 1 || publisher["bytes"].([]byte)[0] != 1 {
		t.Fatalf("payload mutation crossed isolation: reader=%v/%v publisher=%v", readerKey, readerCount, publisher)
	}
}

func TestEventParallelPayloadHasNoSharedMutableReference(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	payload := []byte{0}
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	go func() {
		<-arrived
		<-arrived
		close(release)
	}()
	for _, id := range []string{"a", "b"} {
		mustSubscribe(t, hub, id, "parallel-bytes", func(_ context.Context, call *Call) (any, error) {
			arrived <- struct{}{}
			<-release
			call.Args[0].([]byte)[0] = id[0]
			return nil, nil
		}, false)
	}
	if _, err := hub.Parallel(t.Context(), "parallel-bytes", payload); err != nil {
		t.Fatal(err)
	}
	if payload[0] != 0 {
		t.Fatalf("publisher byte mutated to %d", payload[0])
	}
}

func TestEventPayloadCloningPreservesCyclesAndTypes(t *testing.T) {
	hub, _ := testHub(t)
	hub.Start()
	var cyclic map[string]any
	cyclic = map[string]any{}
	cyclic["self"] = cyclic
	var cyclicErr error
	mustSubscribe(t, hub, "cycle", "cyclic", func(_ context.Context, call *Call) (any, error) {
		root := call.Args[0].(map[string]any)
		child := root["self"].(map[string]any)
		if reflect.ValueOf(child).Pointer() != reflect.ValueOf(root).Pointer() {
			cyclicErr = errors.New("cycle identity was not preserved")
		}
		child["added"] = true
		return nil, nil
	}, false)
	if _, err := hub.Serial(t.Context(), "cyclic", cyclic); err != nil {
		t.Fatal(err)
	}
	if cyclicErr != nil || cyclic["added"] != nil {
		t.Fatalf("cyclic clone failed: err=%v publisher=%v", cyclicErr, cyclic)
	}

	node := &eventPayloadNode{Name: "root", Data: []byte{4, 5}}
	node.Next = node
	var nodeErr error
	mustSubscribe(t, hub, "node", "node", func(_ context.Context, call *Call) (any, error) {
		got := call.Args[0].(*eventPayloadNode)
		if got.Next != got {
			nodeErr = errors.New("pointer cycle identity was not preserved")
		}
		got.Name = "changed"
		got.Data[0] = 9
		got.Next.Name = "changed-next"
		return nil, nil
	}, false)
	if _, err := hub.Serial(t.Context(), "node", node); err != nil {
		t.Fatal(err)
	}
	if nodeErr != nil || node.Name != "root" || node.Data[0] != 4 {
		t.Fatalf("pointer clone failed: err=%v node=%+v", nodeErr, node)
	}

	var called atomic.Int32
	mustSubscribe(t, hub, "reject", "reject", func(context.Context, *Call) (any, error) {
		called.Add(1)
		return nil, nil
	}, false)
	if _, err := hub.Serial(t.Context(), "reject", func() {}); !errors.Is(err, ErrPayload) || called.Load() != 0 {
		t.Fatalf("function payload accepted: err=%v calls=%d", err, called.Load())
	}
	deep := []any{"leaf"}
	for range maxPayloadDepth + 2 {
		deep = []any{deep}
	}
	if _, err := hub.Serial(t.Context(), "reject", deep); !errors.Is(err, ErrPayload) || called.Load() != 0 {
		t.Fatalf("oversized payload accepted: err=%v calls=%d", err, called.Load())
	}
	hub.Emit(t.Context(), "reject", func() {})
	if called.Load() != 0 {
		t.Fatal("emit dispatched uncloneable payload")
	}
}
