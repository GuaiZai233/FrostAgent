package modelservice

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

type nativeSession struct {
	Session
	chat func(context.Context, core.ChatRequest, func(string) error) (*core.ChatResponse, error)
}

func (s nativeSession) CatalogRevision() int64 { return 1 }
func (s nativeSession) Chat(ctx context.Context, _ Workload, req core.ChatRequest, _ time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	var send func(string) error
	if emit != nil {
		send = func(text string) error { return emit(ctx, text) }
	}
	return s.chat(ctx, req, send)
}

func attach(t *testing.T, s Session) (*pluginlife.Manager, *Client) {
	t.Helper()
	g := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	})
	provider := pluginlife.Definition{ID: "another-provider", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{Name},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			return Provide(r, func(context.Context) (Session, error) { return s, nil })
		},
	}
	var client atomic.Pointer[Client]
	consumer := pluginlife.Definition{ID: "consumer", Version: "test", Source: pluginlife.Native, RequiresServices: []string{Name},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			client.Store(ForRun(r))
			return nil
		},
	}
	for _, def := range []pluginlife.Definition{provider, consumer} {
		if err := g.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	return g, client.Load()
}

func TestNativeModelCallsAreTypedAndInstanceBound(t *testing.T) {
	type privateKey struct{}
	ctx := context.WithValue(t.Context(), privateKey{}, true)
	calls := 0
	var late func(string) error
	session := nativeSession{chat: func(inner context.Context, req core.ChatRequest, emit func(string) error) (*core.ChatResponse, error) {
		calls++
		if inner.Value(privateKey{}) != nil {
			t.Error("private context passed to provider")
		}
		if len(req.Messages) != 1 || !req.Messages[0].SystemTrigger {
			t.Error("native-only message metadata lost")
		}
		late = emit
		return &core.ChatResponse{}, emit("first")
	}}
	_, a := attach(t, session)
	_, b := attach(t, session)
	snap := a.Snapshot(ctx)
	req := core.ChatRequest{Messages: []core.ChatMessage{{SystemTrigger: true, Role: core.RoleSystem, Content: "trigger"}}}
	if _, err := b.Provider(WorkloadDialogue, 0).Chat(b.WithSnapshot(ctx, snap), req); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("foreign snapshot: %v", err)
	}
	other := b.Snapshot(ctx)
	if _, err := other.service.CallOperation(ctx, "chat", invocation{ticket: snap.ticket, input: chat{workload: WorkloadDialogue}}); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("foreign ticket: %v", err)
	}
	if _, err := snap.service.CallOperation(ctx, "chat", map[string]any{"ticket": 1}); !errors.Is(err, pluginlife.ErrOperation) {
		t.Fatalf("forged ticket: %v", err)
	}
	seen := 0
	if _, err := a.Provider(WorkloadDialogue, 0).Stream(a.WithSnapshot(ctx, snap), req, func(context.Context, string) error { seen++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := late("late"); !errors.Is(err, pluginlife.ErrRetired) || seen != 1 || calls != 1 {
		t.Fatalf("late stream: %v; seen=%d calls=%d", err, seen, calls)
	}
}

func TestNativeModelSameRunAndSinkFailure(t *testing.T) {
	failure := errors.New("stop sink")
	graph, a := attach(t, nativeSession{chat: func(_ context.Context, _ core.ChatRequest, emit func(string) error) (*core.ChatResponse, error) {
		resp := &core.ChatResponse{Message: core.ChatMessage{ToolCalls: []core.ToolCall{{ID: "partial"}}}}
		if emit != nil {
			return resp, emit("delta")
		}
		return resp, nil
	}})
	var second *Client
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: "sibling", Version: "test", Source: pluginlife.Native,
		RequiresServices: []string{Name}, Activate: func(_ context.Context, r *pluginlife.Run) error {
			second = ForRun(r)
			return nil
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	ctx := a.WithSnapshot(t.Context(), a.Snapshot(t.Context()))
	if _, err := second.Provider(WorkloadDialogue, 0).Chat(ctx, core.ChatRequest{}); !errors.Is(err, pluginlife.ErrRetired) {
		t.Errorf("sibling reused consumer snapshot: %v", err)
	}
	if _, err := ForRun(a.run.Load()).Provider(WorkloadDialogue, 0).Chat(ctx, core.ChatRequest{}); err != nil {
		t.Errorf("second client of same generation: %v", err)
	}
	p := a.Provider(WorkloadDialogue, 0)
	if out, err := p.Stream(ctx, core.ChatRequest{}, func(context.Context, string) error { return failure }); out != nil || !errors.Is(err, failure) {
		t.Errorf("partial tool returned or sink error lost: result=%v err=%v", out != nil, err)
	}
	if out, err := p.Stream(ctx, core.ChatRequest{}, func(context.Context, string) error { panic("private sink failure") }); out != nil || err == nil {
		t.Error("accepted panicking sink")
	}
	if _, ok := graph.ServiceStatus(Name); !ok {
		t.Error("consumer panic retired shared service")
	}
	if _, err := second.Provider(WorkloadDialogue, 0).Chat(t.Context(), core.ChatRequest{}); err != nil {
		t.Errorf("service unavailable to sibling after consumer panic: %v", err)
	}
}

func TestNativeModelProviderPanicStillRetiresService(t *testing.T) {
	graph, client := attach(t, nativeSession{chat: func(context.Context, core.ChatRequest, func(string) error) (*core.ChatResponse, error) {
		panic("provider failure")
	}})
	if out, err := client.Provider(WorkloadDialogue, 0).Chat(t.Context(), core.ChatRequest{}); out != nil || err == nil {
		t.Fatal("provider failure not returned")
	}
	if _, ok := graph.ServiceStatus(Name); ok {
		t.Fatal("provider panic treated as a consumer error")
	}
}

func TestNativeModelRetirementRejectsLateStreamAndDrains(t *testing.T) {
	entered, retired, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	g, client := attach(t, nativeSession{chat: func(ctx context.Context, _ core.ChatRequest, emit func(string) error) (*core.ChatResponse, error) {
		close(entered)
		<-ctx.Done()
		if err := emit("late"); !errors.Is(err, pluginlife.ErrRetired) {
			t.Errorf("emit after retirement: %v", err)
		}
		close(retired)
		<-release
		return &core.ChatResponse{Message: core.ChatMessage{Content: "late"}}, nil
	}})
	result := make(chan error, 1)
	go func() {
		resp, err := client.Provider(WorkloadDialogue, 0).Stream(t.Context(), core.ChatRequest{}, func(context.Context, string) error { t.Error("late delta accepted"); return nil })
		if resp != nil {
			t.Error("late result accepted")
		}
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("call never started")
	}
	disabled := make(chan error, 1)
	go func() { disabled <- g.Disable("another-provider") }()
	select {
	case <-retired:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("provider was not canceled")
	}
	select {
	case <-disabled:
		close(release)
		t.Fatal("disable skipped drain")
	default:
	}
	close(release)
	if err := <-result; !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("result: %v", err)
	}
	if err := <-disabled; err != nil {
		t.Fatal(err)
	}
}
