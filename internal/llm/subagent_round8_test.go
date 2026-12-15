package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestRunSubagentDeniedResumeKeepsCheckpoint(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.Security = security.NewController(t.TempDir())
	principal, err := security.NewPrincipal("qq", "u1")
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorPlatform: "qq", ActorUserID: "u1"})
	first, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	if err := engine.Security.Lock(principal, "test"); err != nil {
		t.Fatal(err)
	}
	denied, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: first.RunID})
	if err != nil || denied.Status != SubagentStatusFailed {
		t.Fatalf("denied = %+v err = %v", denied, err)
	}
	if err := engine.Security.Unlock(principal); err != nil {
		t.Fatal(err)
	}
	resumed, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: first.RunID})
	if err != nil || resumed.Status != SubagentStatusOK || resumed.RunID != first.RunID {
		t.Fatalf("checkpoint was consumed by the denied attempt: %+v err = %v", resumed, err)
	}
}

func TestRunSubagentRevocationReleaseDoesNotHoldTheSlot(t *testing.T) {
	for name, decision := range map[string]string{"reserved": billing.DecisionReserved, "welcome": billing.DecisionWelcome} {
		t.Run(name, func(t *testing.T) {
			var released atomic.Int32
			var engine *Engine
			principal, err := security.NewPrincipal("qq", "u1")
			if err != nil {
				t.Fatal(err)
			}
			unblock := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/release") {
					released.Add(1)
					<-unblock
					_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Status: billing.StatusReleased}})
					return
				}
				_ = engine.Security.Lock(principal, "test")
				result := billing.LLMReservationResult{Decision: decision, Status: billing.StatusReserved, BalanceMinor: 4000}
				if decision == billing.DecisionReserved {
					result.ReservationID = "res_slow"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()
			defer close(unblock)
			provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
				return textResponse("must not be called"), nil
			}}
			engine, _ = newSubagentTestEngine(provider, &recordingSandbox{})
			engine.Security = security.NewController(t.TempDir())
			engine.BillingClient = billing.NewClient(server.URL, "test-token", 5*time.Second)
			engine.BillingConfig = billing.Config{Enabled: true, Timeout: 5 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
			ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorPlatform: "qq", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
			start := time.Now()
			report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("run waited for the release: %s", elapsed)
			}
			if err != nil || report.Status != SubagentStatusFailed || provider.calls() != 0 {
				t.Fatalf("report = %+v err = %v calls = %d", report, err, provider.calls())
			}
			time.Sleep(200 * time.Millisecond)
			want := int32(1)
			if decision == billing.DecisionWelcome {
				want = 0
			}
			if released.Load() != want {
				t.Fatalf("release requests = %d, want %d", released.Load(), want)
			}
		})
	}
}

// stallingSandbox ignores cancellation, like a backend waiting on a
// provisioning lock.
type stallingSandbox struct{ release chan struct{} }

func (s *stallingSandbox) Exec(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
	<-s.release
	zero := 0
	return sandbox.ExecResult{ExitCode: &zero}, nil
}
func (s *stallingSandbox) Release(context.Context, string) error { return nil }
func (s *stallingSandbox) Health(context.Context) error          { return nil }

func TestRunSubagentSandboxProbeRespectsRunTimeout(t *testing.T) {
	box := &stallingSandbox{release: make(chan struct{})}
	defer close(box.release)
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("unreachable"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, box)
	engine.SubagentRunTimeout = 100 * time.Millisecond
	start := time.Now()
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("sandbox probe outlived the run timeout: %s", elapsed)
	}
	if err != nil || report.Status != SubagentStatusPartial || provider.calls() != 0 {
		t.Fatalf("report = %+v err = %v calls = %d", report, err, provider.calls())
	}
}

func TestRunSubagentSettlementFailureDropsUnreviewedText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/commit") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_x", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		resp := toolCallResponse("", subagent.ToolExecuteCommand, `{"command":"ec`)
		resp.Message.Content = "UNREVIEWEDTEXT"
		resp.OutputTruncated = true
		return resp, nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
	if _, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"}); err != nil {
		t.Fatal(err)
	}
	if transcriptContains(savedTranscript(t, engine), "UNREVIEWEDTEXT") {
		t.Fatal("text that never passed the report gate was checkpointed")
	}
}

func TestRunSubagentMarksCallStartedWhenToolRuns(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	tool := newToggleTool(subagent.ToolExecuteCommand)
	e.SubagentTools = map[string]ToolExecutor{subagent.ToolExecuteCommand: tool}
	run := mustRun(ctx)
	var started atomic.Int32
	request, _ := e.childTools(WithRunContext(ctx, run), e.registryFor(true), []string{subagent.ToolExecuteCommand}, true)
	_, step, err := e.runSubagentTool(request, run,
		"", core.ToolCall{ID: "c1", Type: "function", Function: core.ToolCallFunction{Name: subagent.ToolExecuteCommand, Arguments: `{"command":"true"}`}},
		func() bool { started.Add(1); return true }, func(string) {})
	if err != nil || !step.OK || started.Load() != 1 || tool.runs.Load() != 1 {
		t.Fatalf("step = %+v err = %v started = %d runs = %d", step, err, started.Load(), tool.runs.Load())
	}
}
