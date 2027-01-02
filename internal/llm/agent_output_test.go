package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestAgentReviewedOutputRequiresController(t *testing.T) {
	e := &Engine{Provider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		t.Error("unconfigured stream started the model")
		return textResponse("unchecked"), nil
	})}
	out := e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "input"}}, RunContext{}, NewTransientReplyLog(), func(context.Context, string) error {
		t.Error("stream received unchecked output")
		return nil
	})
	if !out.Silent || out.Content != "" || !errors.Is(out.Error, pluginlife.ErrOperation) {
		t.Fatal("missing controller was not rejected")
	}
}

func TestAgentReviewedOutput(t *testing.T) {
	for _, mode := range []string{"text", "filter", "silent", "block", "failure", "tool only", "placeholder", "local error"} {
		t.Run(mode, func(t *testing.T) {
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			draft := "prefix " + strings.Repeat("文本🦊\n", 1024) + "suffix"
			switch mode {
			case "silent":
				draft = AssistantSilentMarker
			case "placeholder":
				draft = "(empty)"
			}
			var reviewed atomic.Bool
			controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
				if in.Stage != security.StageModelOutput {
					t.Errorf("unexpected stage: %v", in.Stage)
				}
				reviewed.Store(true)
				switch mode {
				case "filter":
					return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelHigh}, nil
				case "block":
					return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelCritical}, nil
				case "failure":
					return security.ClassificationResult{}, errors.New("private error")
				}
				return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
			}})
			e := &Engine{Security: controller, MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil)}
			e.Provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				if mode == "local error" {
					return nil, errors.New("private failure")
				}
				return textResponse(draft), nil
			})
			session := e.SessionManager.GetOrCreate("private:fixture")
			run := RunContext{SessionID: session.ID(), Epoch: session.Epoch(), ActorUserID: "actor", ActorPlatform: "fixture"}
			log := NewPublicReplyLog(session, run.Epoch)
			if mode == "tool only" || mode == "placeholder" {
				log.Record("tool response", nil)
				run.Awareness = mode == "tool only"
			}
			initial := len(session.Snapshot())
			var chunks []string
			out := e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "private input"}}, run, log, func(ctx context.Context, text string) error {
				if _, ok := RunContextFromContext(ctx); ok || runtimescope.FromContext(ctx) != nil {
					t.Error("private authority crossed reply boundary")
				}
				if !reviewed.Load() || text == "" || !utf8.ValidString(text) || ctx.Err() != nil {
					t.Error("invalid or premature chunk")
				}
				chunks = append(chunks, text)
				return nil
			})
			want := ""
			switch mode {
			case "text":
				want = draft
				if len(chunks) < 2 {
					t.Error("expected multiple chunks")
				}
			case "filter":
				want = security.SanitizedMessageForCategory(security.RiskCategoryMaliciousExecution)
			}
			if strings.Join(chunks, "") != want || want != "" && (out.Content != want || out.Error != nil) {
				t.Errorf("unexpected output: chunks=%d silent=%t blocked=%t err=%v", len(chunks), out.Silent, out.OutputBlocked, out.Error)
			}
			if len(session.Snapshot()) != initial || log.acknowledgedFinalText != nil {
				t.Fatal("stream callback acknowledged a message")
			}
			if mode == "text" {
				log.RecordFinalProgress(want, nil)
				if !log.CommitFinal(want, false) || len(session.Snapshot()) != 1 {
					t.Fatal("stream broke final ACK")
				}
			}
		})
	}
}

// The model stream belongs to the provider adapter, not to the Agent consumer.
// Both a tool turn and a final draft emit upstream data before final review.
type outputStreamSession struct{ turnModelSession }

func (s *outputStreamSession) Chat(ctx context.Context, w modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if emit == nil || w != modelservice.WorkloadDialogue {
		return nil, errors.New("expected dialogue stream")
	}
	if s.calls.Add(1) == 1 {
		if err := emit(ctx, "private tool draft"); err != nil {
			return nil, err
		}
		return injectionCalls("probe"), nil
	}
	if !transcriptContains(req.Messages, "private tool result") {
		return nil, errors.New("missing tool result")
	}
	for _, part := range []string{"private ", "final draft"} {
		if err := emit(ctx, part); err != nil {
			return nil, err
		}
	}
	return textResponse("private final draft"), nil
}

func TestAgentReviewedOutputModelStream(t *testing.T) {
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	defer scope.Cancel()
	graph := pluginlife.New(scope.Lifetime(), nil)
	defer graph.Close()
	model := &outputStreamSession{turnModelSession{model: "fixture-model"}}
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
	}}, true); err != nil {
		t.Fatal(err)
	}
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
		if in.Stage == security.StageModelOutput {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return security.ClassificationResult{}, ctx.Err()
			}
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelHigh}, nil
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
	}})
	e := registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: controller})()
	var upstream, tools, output atomic.Int32
	e.ToolRegistry = map[string]ToolExecutor{"probe": injectionTool{"probe", func() (string, error) { tools.Add(1); return "private tool result", nil }}}
	provider := e.Models.Dialogue(3 * time.Second)
	e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		return provider.Stream(ctx, req, func(context.Context, string) error { upstream.Add(1); return nil })
	})
	var received strings.Builder
	done := make(chan agentservice.Delivery, 1)
	go func() {
		done <- e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "fixture"}}, RunContext{ActorPlatform: "fixture", ActorUserID: "actor"}, NewTransientReplyLog(), func(_ context.Context, text string) error { output.Add(1); received.WriteString(text); return nil })
	}()
	receiveInjection(t, entered)
	if upstream.Load() != 3 || tools.Load() != 1 || model.calls.Load() != 2 || output.Load() != 0 {
		t.Errorf("deltas=%d tools=%d requests=%d output=%d", upstream.Load(), tools.Load(), model.calls.Load(), output.Load())
	}
	resume()
	out := receiveInjection(t, done)
	if out.Error != nil || received.String() != security.SanitizedMessageForCategory(security.RiskCategoryMaliciousExecution) || out.Content != received.String() {
		t.Errorf("wrong reviewed output: chunks=%d err=%v", output.Load(), out.Error)
	}
}

func TestAgentReviewedOutputInterrupted(t *testing.T) {
	for _, mode := range []string{"cancel", "reset", "lock", "callback error", "panic", "model retired"} {
		t.Run(mode, func(t *testing.T) {
			s := new(admissionSession)
			models, graph := admissionModels(t, s)
			e := &Engine{Security: security.NewController(t.TempDir()), SessionManager: NewInactiveSessionManager(nil), Models: models, Provider: models.Dialogue(time.Second), MaxIterations: 1}
			s.respond = func(out *core.ChatResponse) { out.Message.Content = strings.Repeat("reviewed ", 2048) }
			ledger := trackForward(t, e, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			session := e.SessionManager.GetOrCreate("private:fixture")
			run := RunContext{SessionID: session.ID(), Epoch: session.Epoch(), Context: ctx, ActorUserID: "actor", ActorPlatform: "fixture", Billing: ledger.state}
			log := NewPublicReplyLog(session, run.Epoch)
			calls := 0
			stop := errors.New("consumer stopped")
			out := e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "input"}}, run, log, func(context.Context, string) error {
				calls++
				if ledger.commits.Load() != 1 {
					t.Error("stream started before settlement")
				}
				switch mode {
				case "cancel":
					cancel()
				case "reset":
					return e.SessionManager.ResetSession(run.SessionID)
				case "lock":
					return e.Security.Access.Lock(runActor(run), "fixture")
				case "callback error":
					return stop
				case "panic":
					panic("private sink details")
				case "model retired":
					return graph.Disable("fixture-provider")
				}
				return nil
			})
			if calls != 1 || !out.Silent || out.Error == nil || out.Content != "" || out.Usage.TotalTokens != 3 || log.finalMessage != nil || log.Confirmed() || len(session.Snapshot()) != 0 {
				t.Fatalf("chunks=%d silent=%t err=%v usage=%v", calls, out.Silent, out.Error, out.Usage)
			}
			if mode == "callback error" && !errors.Is(out.Error, stop) || strings.Contains(out.Error.Error(), "private sink details") {
				t.Error("unexpected sink error")
			}
		})
	}
}

func TestAgentReviewedOutputTurnIsolation(t *testing.T) {
	e := &Engine{Security: security.NewController(t.TempDir()), MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil)}
	e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse(strings.Repeat(req.Messages[len(req.Messages)-1].Content.(string), 2048)), nil
	})
	first := e.SessionManager.GetOrCreate("private:first")
	second := e.SessionManager.GetOrCreate("private:second")
	old := first.ReserveSequenceTurn("sender", true, false)
	old.Wait()
	entered := make(chan struct{})
	closed := make(chan agentservice.Delivery, 1)
	var calls atomic.Int32
	go func() {
		defer old.Done()
		messages, _, _ := first.PrepareTurnMessages(old, "old", "old", nil)
		run := RunContext{SessionID: first.ID(), Turn: old, Epoch: old.Epoch(), ActorPlatform: "fixture", ActorUserID: "sender"}
		closed <- e.StreamForDelivery(messages, run, NewTransientReplyLog(), func(ctx context.Context, part string) error {
			if calls.Add(1) != 1 || strings.Contains(part, "other") {
				t.Error("old turn received another fragment")
				return context.Canceled
			}
			close(entered)
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
				t.Error("callback not canceled by successor")
			}
			return nil
		})
	}()
	receiveInjection(t, entered)
	var received strings.Builder
	run := RunContext{SessionID: second.ID(), ActorPlatform: "fixture", ActorUserID: "sender"}
	other := e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "other"}}, run, NewTransientReplyLog(), func(_ context.Context, part string) error {
		received.WriteString(part)
		return nil
	})
	if other.Error != nil || received.String() != strings.Repeat("other", 2048) {
		t.Errorf("independent session interrupted or crossed: %v", other.Error)
	}
	next := first.ReserveSequenceTurn("sender", true, false)
	defer next.Done()
	out := receiveInjection(t, closed)
	next.Wait()
	if calls.Load() != 1 || !errors.Is(out.Error, context.Canceled) || !out.Silent || out.Content != "" {
		t.Fatalf("old output not revoked: chunks=%d err=%v", calls.Load(), out.Error)
	}
}

func TestAgentReviewedOutputRetirement(t *testing.T) {
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	defer scope.Cancel()
	graph := pluginlife.New(scope.Lifetime(), nil)
	defer graph.Close()
	model := &turnModelSession{model: strings.Repeat("reply", 2400)}
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
	}}, true); err != nil {
		t.Fatal(err)
	}
	current := registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: security.NewController(t.TempDir())})
	e := current()
	entered, release := make(chan context.Context, 1), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	result := make(chan agentservice.Delivery, 1)
	var calls atomic.Int32
	go func() {
		result <- e.StreamForDelivery([]ChatMessage{{Role: "user", Content: "input"}}, RunContext{ActorPlatform: "fixture", ActorUserID: "actor"}, NewTransientReplyLog(), func(ctx context.Context, text string) error { calls.Add(1); entered <- ctx; <-release; return nil })
	}()
	callback := receiveInjection(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- graph.Disable(AgentPluginID) }()
	receiveInjection(t, callback.Done())
	select {
	case <-disabled:
		t.Fatal("retired before callback returned")
	case <-time.After(35 * time.Millisecond):
	}
	resume()
	if err := receiveInjection(t, disabled); err != nil {
		t.Fatal(err)
	}
	out := receiveInjection(t, result)
	if out.Content != "" || !out.Silent || out.Error == nil || calls.Load() != 1 || model.calls.Load() != 1 {
		t.Fatal("late stream output")
	}
}
