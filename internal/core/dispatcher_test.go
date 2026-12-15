package core

import (
	"context"
	"errors"
	"testing"
)

type mockAdapter struct {
	id      string
	lastMsg OutgoingMessage
	err     error
}

func (m *mockAdapter) ID() string {
	return m.id
}

func (m *mockAdapter) Send(ctx context.Context, msg OutgoingMessage) error {
	m.lastMsg = msg
	return m.err
}

func TestDefaultDispatcher(t *testing.T) {
	d := NewDefaultDispatcher()

	mockOneBot := &mockAdapter{id: "onebot"}
	mockFixture := &mockAdapter{id: "fixture"}

	d.RegisterAdapter(mockOneBot)
	d.RegisterAdapter(mockFixture)

	// Test GetAdapter
	if a, ok := d.GetAdapter("onebot"); !ok || a.ID() != "onebot" {
		t.Errorf("GetAdapter(onebot) failed, got %v, ok=%v", a, ok)
	}

	// Test ListAdapters
	list := d.ListAdapters()
	if len(list) != 2 {
		t.Errorf("ListAdapters() len=%d, want 2", len(list))
	}

	// Test Dispatch success
	msg := OutgoingMessage{
		TargetID: "12345",
		Content:  "Hello Dispatcher",
		Platform: "onebot",
	}
	if err := d.Dispatch(context.Background(), "onebot", msg); err != nil {
		t.Errorf("Dispatch to onebot failed: %v", err)
	}
	if mockOneBot.lastMsg.Content != "Hello Dispatcher" {
		t.Errorf("mockOneBot did not receive message, got: %+v", mockOneBot.lastMsg)
	}

	// Test Dispatch to unknown platform
	if err := d.Dispatch(context.Background(), "unknown", msg); err == nil {
		t.Errorf("expected error dispatching to unknown platform, got nil")
	}

	// Test UnregisterAdapter
	d.UnregisterAdapter("onebot")
	if _, ok := d.GetAdapter("onebot"); ok {
		t.Errorf("expected onebot to be unregistered")
	}

	// Test error propagation
	mockFixture.err = errors.New("send failed")
	if err := d.Dispatch(context.Background(), "fixture", msg); err == nil || err.Error() != "send failed" {
		t.Errorf("expected send failed error, got %v", err)
	}
}

type ackAdapter struct {
	*mockAdapter
	confirm func(context.Context, OutgoingMessage) error
}

func (a ackAdapter) SendConfirmed(ctx context.Context, msg OutgoingMessage) error {
	return a.confirm(ctx, msg)
}

func TestDispatchConfirmedRequiresAdapterACK(t *testing.T) {
	d := NewDefaultDispatcher()
	plain := &mockAdapter{id: "fixture"}
	d.RegisterAdapter(plain)
	msg := OutgoingMessage{Content: "one submission"}
	if err := d.DispatchConfirmed(t.Context(), plain.id, msg); err == nil || plain.lastMsg.Content != "" {
		t.Fatalf("plain Send cannot confirm delivery: err=%v msg=%+v", err, plain.lastMsg)
	}
	// Replace the registered adapter without changing the caller. Neither
	// rejection nor an unknown outcome may result in a second submission.
	for _, want := range []error{nil, errors.New("rejected"), ErrDeliveryUnconfirmed, context.Canceled} {
		ctx, cancel := context.WithCancel(t.Context())
		if want == context.Canceled {
			cancel()
		}
		calls := 0
		d.RegisterAdapter(ackAdapter{plain, func(got context.Context, m OutgoingMessage) error {
			calls++
			if got != ctx || m.Content != msg.Content {
				t.Errorf("lost request context or payload")
			}
			if got.Err() != nil {
				return got.Err()
			}
			return want
		}})
		err := d.DispatchConfirmed(ctx, plain.id, msg)
		cancel()
		if err != want || calls != 1 || plain.lastMsg.Content != "" {
			t.Fatalf("want %v, got %v with %d confirmed calls and plain send %+v", want, err, calls, plain.lastMsg)
		}
	}
}
