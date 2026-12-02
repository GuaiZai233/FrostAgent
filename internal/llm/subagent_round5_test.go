package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestSubagentRunStoreLatestResumeIsExclusive(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	for _, id := range []string{"sa_old", "sa_new"} {
		store.put("s1", subagentSavedRun{runID: id, agent: "coder", owner: "u1", messages: []core.ChatMessage{{Role: core.RoleUser, Content: id}}}, now)
	}
	first, release, outcome := store.resume("s1", "u1", SubagentResumeLatest, "coder", 0, now)
	if outcome != subagentResumed || first.runID != "sa_new" {
		t.Fatalf("first latest = %q outcome %d", first.runID, outcome)
	}
	// A second "latest" while the first is still active must not take the
	// older run.
	if second, _, outcome := store.resume("s1", "u1", SubagentResumeLatest, "coder", 0, now); outcome != subagentResumeBusy {
		t.Fatalf("second latest took %q (outcome %d) while the first was active", second.runID, outcome)
	}
	// An explicit run ID is still served.
	if run, other, outcome := store.resume("s1", "u1", "sa_old", "coder", 0, now); outcome != subagentResumed || run.runID != "sa_old" {
		t.Fatalf("explicit resume = %q outcome %d", run.runID, outcome)
	} else {
		other()
	}
	release()
	if _, _, outcome := store.resume("s1", "u1", SubagentResumeLatest, "coder", 0, now); outcome != subagentResumeMissing {
		t.Fatalf("outcome = %d, want missing once both runs were taken", outcome)
	}
}

func TestFlattenToolHistoryRemovesNativeToolBlocks(t *testing.T) {
	in := []core.ChatMessage{
		{Role: core.RoleSystem, Content: "sys"},
		{Role: core.RoleAssistant, Content: "running", ToolCalls: []core.ToolCall{{ID: "c1", Type: "function", Function: core.ToolCallFunction{Name: "execute_command", Arguments: `{"command":"ls"}`}}}},
		{Role: core.RoleTool, ToolCallID: "c1", Content: "a.go"},
	}
	out := flattenToolHistory(in)
	if len(in[1].ToolCalls) != 1 || in[2].Role != core.RoleTool {
		t.Fatal("flattenToolHistory modified its input")
	}
	for _, msg := range out {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool || msg.ToolCallID != "" {
			t.Fatalf("native tool block left: %+v", msg)
		}
	}
	if !transcriptContains(out, "execute_command") || !transcriptContains(out, `{"command":"ls"}`) || !transcriptContains(out, "a.go") {
		t.Fatalf("flattened history lost content: %+v", out)
	}
}

func TestRunSubagentResumeWithoutSandboxSendsNoToolBlocks(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"go test ./..."}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	first, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	// The sandbox is gone when the run is resumed.
	engine.SandboxBackend = nil
	engine.ToolRegistry = map[string]ToolExecutor{}
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: first.RunID}); err != nil {
		t.Fatal(err)
	}
	req := provider.requestAt(2)
	if len(req.Tools) != 0 {
		t.Fatalf("tools = %v", subagentToolNames(req.Tools))
	}
	for _, msg := range req.Messages {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool {
			t.Fatalf("tool-less request still carries a tool block: %+v", msg)
		}
	}
	if !transcriptContains(req.Messages, "go test ./...") {
		t.Fatal("resumed request lost the earlier tool call")
	}
}

func TestRunSubagentFinalTurnSurvivesSettlementFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/commit") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
			ReservationID: "res_final", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000,
		}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, _ int, req core.ChatRequest) (*core.ChatResponse, error) {
		resp := toolCallResponse("late", subagent.ToolExecuteCommand, `{"command":"SECRETARGS"}`)
		resp.Message.Content = "最终汇报"
		return resp, nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentMaxIterations = 1
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusPartial || report.Report != "最终汇报" {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	for _, msg := range savedTranscript(t, engine) {
		for _, call := range msg.ToolCalls {
			if strings.Contains(call.Function.Arguments, "SECRETARGS") {
				t.Fatal("unreviewed final-turn arguments were checkpointed")
			}
		}
	}
}

func TestRunSubagentResumeRestoresFinalReportWarning(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return textResponse("REPORTMARK 完成"), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	aggressiveSecurity(engine, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult && strings.Contains(input.Content, "REPORTMARK") {
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelMedium}, nil
		}
		return passResult()
	})
	first, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: first.RunID}); err != nil {
		t.Fatal(err)
	}
	resumed := provider.requestAt(1).Messages
	if len(resumed) < 2 || resumed[1].Role != core.RoleSystem || !strings.Contains(messageText(resumed[1].Content), security.MediumRiskWarningNotice) {
		t.Fatalf("resumed request lost the report warning: %+v", resumed[:min(2, len(resumed))])
	}
}

func TestRunSubagentProviderTruncatedReportIsPartial(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		resp := textResponse("写到一半")
		resp.OutputTruncated = true
		return resp, nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusPartial || !strings.HasPrefix(report.Report, "写到一半") || !strings.Contains(report.Report, "输出长度上限") {
		t.Fatalf("report = %+v err = %v", report, err)
	}
}
