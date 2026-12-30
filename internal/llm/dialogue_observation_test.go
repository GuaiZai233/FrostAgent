package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

type dialogueEvents chan observation.Event

func observeDialogue(t *testing.T, e *Engine) dialogueEvents {
	t.Helper()
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("host-instance")
	bus := observation.New(scope)
	e.InstallObservations(bus.Publisher())
	got := make(dialogueEvents, 32)
	_, err := bus.ForOwner("fixture").Subscribe(func(ctx context.Context, event observation.Event) error {
		if _, ok := RunContextFromContext(ctx); ok || runtimescope.FromContext(ctx) != nil {
			t.Error("observer inherited host authority")
		}
		select {
		case got <- event:
		case <-ctx.Done():
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	bus.Start()
	t.Cleanup(func() { scope.Cancel(); bus.Close(); scope.Wait() })
	return got
}

// A terminal event is the FIFO barrier for a synchronous fixture run. Check
// every invocation has its own correlation ID, even for repeated model IDs.
func (got dialogueEvents) check(t *testing.T, tools, sends int, failed bool) []observation.Event {
	t.Helper()
	want := []observation.Kind{observation.RunStarted}
	for range tools {
		want = append(want, observation.ToolInvoked, observation.ToolCompleted)
	}
	for range sends {
		want = append(want, observation.MessageSent)
	}
	want = append(want, observation.RunCompleted)
	var events []observation.Event
	seen := map[string]bool{}
	for _, kind := range want {
		select {
		case ev := <-got:
			if ev.Type != kind || ev.InstanceID != "host-instance" || ev.RequestID == "" || (len(events) > 0 && ev.RequestID != events[0].RequestID) {
				t.Fatalf("want %s, got %+v after %+v", kind, ev, events)
			}
			switch kind {
			case observation.ToolInvoked:
				if id := ev.Payload.InvocationID; id == "" || seen[id] {
					t.Fatalf("invalid invocation ID: %q", id)
				} else {
					seen[id] = true
				}
			case observation.ToolCompleted:
				prev := events[len(events)-1]
				if ev.Payload.InvocationID != prev.Payload.InvocationID || ev.Owner != prev.Owner {
					t.Fatalf("unpaired tool events: %+v / %+v", prev, ev)
				}
			case observation.RunCompleted:
				if ev.Payload.ReturnedError != failed {
					t.Fatalf("incorrect final error state: %+v", ev)
				}
			}
			events = append(events, ev)
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %s after %+v", kind, events)
		}
	}
	return events
}

func TestFinalACKRefIsPrivateAndGenerationBound(t *testing.T) {
	provider := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("fixture answer"), nil
	})
	old, next := &Engine{Provider: provider}, &Engine{Provider: provider}
	first, second := observeDialogue(t, old), observeDialogue(t, next)
	messages := []ChatMessage{{Role: "user", Content: "fixture prompt"}}
	log := NewTransientReplyLog()
	result := old.RunForDelivery(messages, RunContext{}, log)
	events := first.check(t, 0, 0, false)
	for _, value := range []any{result, log} {
		wire, err := json.Marshal(value)
		if err != nil || strings.Contains(string(wire), events[0].RequestID) {
			t.Fatalf("serialized private ref: %s (%v)", wire, err)
		}
		var copy PublicReplyLog
		if err := json.Unmarshal(wire, &copy); err != nil {
			t.Fatal(err)
		}
		old.ObserveFinalACK(&copy)
	}
	next.ObserveFinalACK(log)
	mock := NewTransientReplyLog()
	old.RunForDelivery(messages, RunContext{Mock: true}, mock)
	first.check(t, 0, 0, false)
	old.ObserveFinalACK(mock)
	old.ObserveFinalACK(log)
	select {
	case ev := <-first:
		if ev.Type != observation.MessageSent || ev.RequestID != events[0].RequestID {
			t.Fatalf("wrong final ACK: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lost valid final ACK")
	}
	// Each following Run is a FIFO barrier against a forged or misrouted ACK.
	old.RunMessagesWithContext(messages, RunContext{})
	next.RunMessagesWithContext(messages, RunContext{})
	first.check(t, 0, 0, false)
	second.check(t, 0, 0, false)
}

func TestDialogueEventsExcludeUnconfirmedMessages(t *testing.T) {
	for _, reason := range []string{"epoch", "cancel", "mock"} {
		t.Run(reason, func(t *testing.T) {
			e := &Engine{SessionManager: NewInactiveSessionManager(nil)}
			got := observeDialogue(t, e)
			tool := recordedTool{ToolExecutor: newToggleTool("send_message"), execute: func(context.Context) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{MessagePayload: "prepared"}, nil
			}}
			if err := e.InstallTools([]ToolExecutor{tool}, nil); err != nil {
				t.Fatal(err)
			}
			session := e.SessionManager.GetOrCreate("fixture-session")
			var hooks atomic.Int32
			run := RunContext{SessionID: session.ID(), Epoch: session.Epoch(), Mock: reason == "mock", SendHook: func(string) error { hooks.Add(1); return nil }}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			q, _ := e.dialogueTools(WithRunContext(ctx, run), e.toolRegistry)
			call := ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}
			inv, _ := q.bind(call)
			s := dialogueServices{engine: e, events: e.observations.StartRun()}
			result, err := s.invoke(q.ctx, inv, call)
			if err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "epoch":
				if err := session.ResetSession(nil); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			}
			s.deliverToolResult(q.ctx, tool.Name(), result, result.Content, inv)
			s.events.Complete(false)
			got.check(t, 1, 0, false)
			if n := hooks.Load(); (run.Mock && n != 1) || (!run.Mock && n != 0) {
				t.Fatalf("hooks=%d", hooks.Load())
			}
		})
	}
}

func TestDialogueEventsRejectForgedAuthorityAndReplay(t *testing.T) {
	var calls, sends atomic.Int32
	e := &Engine{}
	got := observeDialogue(t, e)
	tool := recordedTool{ToolExecutor: newToggleTool("send_message"), execute: func(context.Context) (core.ToolExecutionResult, error) {
		calls.Add(1)
		return core.ToolExecutionResult{Content: "private-output", RawResult: "private-raw", MessagePayload: "private-message"}, nil
	}}
	if err := e.InstallTools([]ToolExecutor{tool}, nil); err != nil {
		t.Fatal(err)
	}
	run := RunContext{InstanceID: "private-claimed-instance", ActorUserID: "private-actor", SessionID: "private-session", Owner: "private-owner", ToolHistoryRunID: "private-request", SendHook: func(string) error { sends.Add(1); return nil }}
	q, _ := e.dialogueTools(WithRunContext(t.Context(), run), e.toolRegistry)
	call := ToolCall{ID: "private-model-id", Function: ToolCallFunction{Name: tool.Name(), Arguments: `{"owner":"private-owner","key":"private-secret"}`}}
	s := dialogueServices{engine: e, events: e.observations.StartRun()}
	forged, _ := q.bind(call)
	if _, err := s.invoke(WithRunContext(q.ctx, run), forged, call); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("forged request accepted: %v", err)
	}
	inv, _ := q.bind(call)
	result, err := s.invoke(q.ctx, inv, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.invoke(q.ctx, inv, call); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("replayed invocation: %v", err)
	}
	for _, want := range []bool{true, false} {
		if _, sent, _ := s.deliverToolResult(q.ctx, tool.Name(), result, result.Content, inv); sent != want {
			t.Fatalf("delivery=%t want %t", sent, want)
		}
	}
	s.events.Complete(false)
	wire, err := json.Marshal(got.check(t, 1, 1, false))
	if err != nil || strings.Contains(string(wire), "private-") || calls.Load() != 1 || sends.Load() != 1 {
		t.Fatalf("calls=%d sends=%d events=%s err=%v", calls.Load(), sends.Load(), wire, err)
	}
}
