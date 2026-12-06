package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

// savedTranscript takes the latest checkpoint of the coder run in s1/u1.
func savedTranscript(t *testing.T, engine *Engine) []core.ChatMessage {
	t.Helper()
	saved, ok := engine.subagentRuns.take(subagentRunKey{session: "s1", owner: "u1", agent: subagent.Coder.Name, epoch: engine.sessionEpoch("s1")}, SubagentResumeLatest, time.Now())
	if !ok {
		t.Fatal("no checkpoint was saved")
	}
	return saved.messages
}

func transcriptContains(messages []core.ChatMessage, needle string) bool {
	for _, msg := range messages {
		if strings.Contains(messageText(msg.Content), needle) {
			return true
		}
	}
	return false
}

func aggressiveSecurity(engine *Engine, t *testing.T, fn func(context.Context, security.ClassificationInput) (security.ClassificationResult, error)) {
	engine.Security = security.NewController(t.TempDir())
	engine.Security.SetMode(security.ControlModeAggressive)
	engine.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: fn})
}

func passResult() (security.ClassificationResult, error) {
	return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
}

func TestRunSubagentInterruptedReviewDropsFinalAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(subagentCtx("s1", "u1"))
	defer cancel()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("UNREVIEWED final answer"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	aggressiveSecurity(engine, t, func(reviewCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if strings.Contains(input.Content, "UNREVIEWED") {
			// The parent is interrupted while the final report is under review.
			cancel()
			<-reviewCtx.Done()
			return security.ClassificationResult{}, reviewCtx.Err()
		}
		return passResult()
	})
	if _, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"}); err == nil {
		t.Fatal("interrupted run did not report cancellation")
	}
	if transcriptContains(savedTranscript(t, engine), "UNREVIEWED") {
		t.Fatal("unreviewed final answer was checkpointed")
	}
}

func TestRunSubagentSlowFinalReviewRespectsRunTimeout(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("SLOW final answer"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentRunTimeout = 100 * time.Millisecond
	aggressiveSecurity(engine, t, func(reviewCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if strings.Contains(input.Content, "SLOW") {
			select {
			case <-reviewCtx.Done():
				return security.ClassificationResult{}, reviewCtx.Err()
			case <-time.After(20 * time.Second):
			}
		}
		return passResult()
	})
	start := time.Now()
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("final review outlived the run timeout: %s", elapsed)
	}
	if err != nil || report.Status != SubagentStatusPartial || strings.Contains(report.Report, "SLOW") {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	if transcriptContains(savedTranscript(t, engine), "SLOW") {
		t.Fatal("answer whose review timed out was checkpointed")
	}
}

func TestRunSubagentMockReviewRespectsRunTimeout(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentRunTimeout = 100 * time.Millisecond
	aggressiveSecurity(engine, t, func(reviewCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolArgument {
			select {
			case <-reviewCtx.Done():
				return security.ClassificationResult{}, reviewCtx.Err()
			case <-time.After(20 * time.Second):
			}
		}
		return passResult()
	})
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Mock: true})
	start := time.Now()
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("mock argument review outlived the run timeout: %s", elapsed)
	}
	if err != nil || report.Status != SubagentStatusPartial || len(command.sessions) != 0 {
		t.Fatalf("report = %+v err = %v executed = %d", report, err, len(command.sessions))
	}
}

func TestRunSubagentWarningsStayOutOfTranscript(t *testing.T) {
	for _, stage := range []security.WatchdogStage{security.StageToolArgument, security.StageToolResult} {
		t.Run(string(stage), func(t *testing.T) {
			tool := newToggleTool(subagent.ToolReadFile)
			tool.run = func(context.Context) (string, error) { return "MARK result", nil }
			provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
				if call == 0 {
					return toolCallResponse("c1", subagent.ToolReadFile, `{"path":"/sandbox/MARK"}`), nil
				}
				return textResponse("done"), nil
			}}
			engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
			engine.SubagentTools[subagent.ToolReadFile] = tool
			aggressiveSecurity(engine, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
				if input.Stage == stage && strings.Contains(input.Content, "MARK") {
					return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelMedium}, nil
				}
				return passResult()
			})
			if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"}); err != nil {
				t.Fatal(err)
			}
			next := provider.requestAt(1).Messages
			if len(next) < 2 || next[1].Role != core.RoleSystem || !strings.Contains(messageText(next[1].Content), "安全审查") {
				t.Fatalf("warning was not sent as a system message: %+v", next)
			}
			for _, msg := range next[2:] {
				if strings.Contains(messageText(msg.Content), security.MediumRiskWarningNotice) {
					t.Fatalf("warning leaked into a %s message", msg.Role)
				}
			}
			if transcriptContains(savedTranscript(t, engine), security.MediumRiskWarningNotice) {
				t.Fatal("warning was saved in the resumable transcript")
			}
		})
	}
}

func TestWithCurrentSecurityNoticeOnlyUpdatesSubagentCalls(t *testing.T) {
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", SecurityNotice: "old"})
	current := RunContext{SessionID: "s1", SecurityNotice: "old\n\nnew"}
	got, _ := RunContextFromContext(withCurrentSecurityNotice(ctx, SubagentToolName, current))
	if got.SecurityNotice != current.SecurityNotice || got.SessionID != "s1" {
		t.Fatalf("use_subagent got notice %q", got.SecurityNotice)
	}
	other, _ := RunContextFromContext(withCurrentSecurityNotice(ctx, "send_message", current))
	if other.SecurityNotice != "old" {
		t.Fatalf("other tool context changed: %q", other.SecurityNotice)
	}
}

// ledgerServer is a billing fake that honors idempotency keys like the real
// service: a repeated key returns the earlier reservation.
type ledgerServer struct {
	mu           sync.Mutex
	byKey        map[string]string
	callIDs      map[string]bool
	commits      map[string]int
	reservations int
}

func (l *ledgerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/billing/llm/reservations" && r.Method == http.MethodPost:
		var body struct {
			CallID string `json:"call_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		key := r.Header.Get("Idempotency-Key")
		id, seen := l.byKey[key]
		if !seen {
			l.reservations++
			id = fmt.Sprintf("res_%d", l.reservations)
			l.byKey[key] = id
			l.callIDs[body.CallID] = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
			ReservationID: id, Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 100000,
		}})
	case strings.HasSuffix(r.URL.Path, "/commit"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/billing/llm/reservations/"), "/commit")
		l.commits[id]++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
			ReservationID: id, Status: billing.StatusCommitted, BalanceMinor: 99000,
		}})
	default:
		http.NotFound(w, r)
	}
}

func TestRunSubagentParallelRunsShareLedgerWithoutCollisions(t *testing.T) {
	const runs = 3
	ledger := &ledgerServer{byKey: map[string]string{}, callIDs: map[string]bool{}, commits: map[string]int{}}
	server := httptest.NewServer(ledger)
	defer server.Close()

	// Every run's first call waits until all runs are in flight, so their
	// reservations really overlap.
	var arrived sync.WaitGroup
	arrived.Add(runs)
	allArrived := make(chan struct{})
	go func() { arrived.Wait(); close(allArrived) }()
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, _ int, req core.ChatRequest) (*core.ChatResponse, error) {
		if last := req.Messages[len(req.Messages)-1]; last.Role == core.RoleUser {
			arrived.Done()
			select {
			case <-allArrived:
			case <-time.After(5 * time.Second):
				return nil, fmt.Errorf("runs did not overlap")
			}
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	state := &BillingRunState{ExternalID: "10001", TaskID: "task_shared", BillingActive: true}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Billing: state})

	var wg sync.WaitGroup
	reports := make([]SubagentReport, runs)
	errs := make([]error, runs)
	for i := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i], errs[i] = engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
		}()
	}
	wg.Wait()
	for i := range runs {
		if errs[i] != nil || reports[i].Status != SubagentStatusOK {
			t.Fatalf("run %d: report = %+v err = %v", i, reports[i], errs[i])
		}
	}
	if !state.Wait(context.Background()) {
		t.Fatal("billing did not settle")
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	const calls = runs * 2
	if ledger.reservations != calls || len(ledger.callIDs) != calls {
		t.Fatalf("reservations = %d call ids = %d, want %d distinct", ledger.reservations, len(ledger.callIDs), calls)
	}
	for id, n := range ledger.commits {
		if n != 1 {
			t.Fatalf("reservation %s settled %d times", id, n)
		}
	}
	if len(ledger.commits) != calls {
		t.Fatalf("settled %d reservations, want %d", len(ledger.commits), calls)
	}
	if usage := state.Usage(); usage.TotalTokens != calls*15 {
		t.Fatalf("combined usage = %+v, want %d tokens", usage, calls*15)
	}
}
