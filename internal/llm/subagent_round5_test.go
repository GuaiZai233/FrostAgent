package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	first, release, outcome := store.resume(subagentRunKey{session: "s1", owner: "u1", agent: "coder"}, SubagentResumeLatest, now)
	if outcome != subagentResumed || first.runID != "sa_new" {
		t.Fatalf("first latest = %q outcome %d", first.runID, outcome)
	}
	// A second "latest" while the first is still active must not take the
	// older run.
	if second, _, outcome := store.resume(subagentRunKey{session: "s1", owner: "u1", agent: "coder"}, SubagentResumeLatest, now); outcome != subagentResumeBusy {
		t.Fatalf("second latest took %q (outcome %d) while the first was active", second.runID, outcome)
	}
	// An explicit run ID is still served.
	if run, other, outcome := store.resume(subagentRunKey{session: "s1", owner: "u1", agent: "coder"}, "sa_old", now); outcome != subagentResumed || run.runID != "sa_old" {
		t.Fatalf("explicit resume = %q outcome %d", run.runID, outcome)
	} else {
		other()
	}
	release()
	if _, _, outcome := store.resume(subagentRunKey{session: "s1", owner: "u1", agent: "coder"}, SubagentResumeLatest, now); outcome != subagentResumeMissing {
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

func TestRunSubagentTruncatedToolCallsAreNotDispatched(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			resp := toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"rm -rf build"}`)
			resp.OutputTruncated = true
			return resp, nil
		}
		return textResponse("done"), nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusOK || len(command.sessions) != 0 {
		t.Fatalf("report = %+v err = %v executed = %d", report, err, len(command.sessions))
	}
	if len(report.Steps) != 1 || report.Steps[0].OK {
		t.Fatalf("steps = %+v", report.Steps)
	}
	if !transcriptContains(provider.requestAt(1).Messages, "输出长度上限") {
		t.Fatal("the model was not told why its calls were skipped")
	}
}

func TestRunSubagentToolLessReplyDropsStrayCalls(t *testing.T) {
	for name, failCommit := range map[string]bool{"settled": false, "settlement failed": true} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/commit") {
					if failCommit {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_t", Status: billing.StatusCommitted, BalanceMinor: 4900}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_t", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000}})
			}))
			defer server.Close()
			provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
				resp := toolCallResponse("stray", subagent.ToolExecuteCommand, `{"command":"SECRETARGS"}`)
				resp.Message.Content = "代码如下"
				return resp, nil
			}}
			engine, _ := newSubagentTestEngine(provider, nil)
			engine.SandboxBackend = nil
			engine.ToolRegistry = map[string]ToolExecutor{}
			engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
			engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
			ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
			report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
			if err != nil || report.Status != SubagentStatusOK || report.Report != "代码如下" || len(provider.requestAt(0).Tools) != 0 {
				t.Fatalf("report = %+v err = %v", report, err)
			}
			for _, msg := range savedTranscript(t, engine) {
				if len(msg.ToolCalls) > 0 || strings.Contains(messageText(msg.Content), "SECRETARGS") {
					t.Fatalf("stray call from a tool-less reply was checkpointed: %+v", msg)
				}
			}
		})
	}
}

func TestExecuteRecordedToolChecksReadinessAfterArchiveWrite(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	tool := newToggleTool("fixture_tool")
	errGone := errors.New("disabled")
	ready := func() error {
		// Disabled while the initial archive record was being written.
		tool.enabled.Store(false)
		return errGone
	}
	if _, err := e.executeRecordedTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}, ready); !errors.Is(err, errGone) {
		t.Fatalf("err = %v", err)
	}
	if tool.runs.Load() != 0 {
		t.Fatal("tool started after it was disabled")
	}
}

func TestRunSubagentReleasesReservationThatArrivesAfterTimeout(t *testing.T) {
	var released atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/release") {
			released.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_late", Status: billing.StatusReleased, BalanceMinor: 5000}})
			return
		}
		// The hold is created, but the answer arrives after the run gave up.
		time.Sleep(400 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_late", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 4000}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("unreachable"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentRunTimeout = 100 * time.Millisecond
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 5*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 5 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	state := &BillingRunState{ExternalID: "10001", BillingActive: true}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", Billing: state})
	start := time.Now()
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("run waited for the reservation: %s", elapsed)
	}
	if err != nil || report.Status != SubagentStatusPartial || provider.calls() != 0 {
		t.Fatalf("report = %+v err = %v calls = %d", report, err, provider.calls())
	}
	if !state.Wait(context.Background()) || released.Load() != 1 {
		t.Fatalf("late reservation released %d times, want 1", released.Load())
	}
}

func TestRunSubagentClippedReportWithWorkDirIsPartial(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse(strings.Repeat("代码", SubagentReportLimit)), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.WorkDir == "" || report.Status != SubagentStatusPartial || !strings.Contains(report.Report, "resume_run_id") {
		t.Fatalf("status = %s workdir = %q tail = %q err = %v", report.Status, report.WorkDir, report.Report[max(0, len(report.Report)-200):], err)
	}
}

func TestRunSubagentTruncatedPartialCallLeavesNoNativeToolBlock(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			// A call cut off by the output limit: no ID, broken arguments.
			resp := toolCallResponse("", subagent.ToolExecuteCommand, `{"command":"ec`)
			resp.OutputTruncated = true
			return resp, nil
		}
		return textResponse("done"), nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusOK || len(command.sessions) != 0 {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	for _, msg := range append(provider.requestAt(1).Messages, savedTranscript(t, engine)...) {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool {
			t.Fatalf("truncated call survived as a native tool block: %+v", msg)
		}
	}
}

func TestRunSubagentClippedReportWithOversizedCheckpointIsNotResumable(t *testing.T) {
	big := strings.Repeat("x", 60<<10)
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		// The final request fits the token budget. Its reply pushes the
		// saved transcript over the checkpoint's byte limit.
		if call < 8 {
			return toolCallResponse("c"+string(rune('a'+call)), subagent.ToolExecuteCommand, `{"command":"cat big"}`), nil
		}
		return textResponse(strings.Repeat("代码", SubagentReportLimit)), nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	command.output = `{"stdout":"` + big + `","stderr":"","exit_code":0,"timed_out":false}`
	engine.SubagentMaxIterations = 12
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Resumable || report.Status != SubagentStatusPartial || strings.Contains(report.Report, "resume_run_id") {
		t.Fatalf("resumable = %t status = %s tail = %q err = %v", report.Resumable, report.Status, report.Report[max(0, len(report.Report)-160):], err)
	}
	if provider.calls() != 9 {
		t.Fatalf("calls = %d, want nine including the final report", provider.calls())
	}
}

func TestRunSubagentPrincipalLockedAfterArgumentReviewBlocksStart(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	tool := newToggleTool(subagent.ToolExecuteCommand)
	e.SubagentTools = map[string]ToolExecutor{subagent.ToolExecuteCommand: tool}
	run := mustRun(ctx)
	run.SessionID = "s1"
	principal, err := runPrincipal(run)
	if err != nil {
		t.Fatal(err)
	}
	aggressiveSecurity(e, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolArgument {
			// Locked after the access check, while the arguments are reviewed.
			if err := e.Security.Lock(principal, "test"); err != nil {
				t.Error(err)
			}
		}
		return passResult()
	})
	started := false
	request, _ := e.childTools(WithRunContext(ctx, run), e.registryFor(true), []string{subagent.ToolExecuteCommand}, true)
	content, step, err := e.runSubagentTool(request, run,
		"", core.ToolCall{ID: "c1", Type: "function", Function: core.ToolCallFunction{Name: subagent.ToolExecuteCommand, Arguments: `{"command":"true"}`}},
		func() bool { started = true; return true }, func(string) {})
	if err != nil || tool.runs.Load() != 0 || started || step.OK || content == "" {
		t.Fatalf("content = %q step = %+v err = %v runs = %d started = %t", content, step, err, tool.runs.Load(), started)
	}
}

func TestRunSubagentSettlementFailureStoresTruncatedCallAsText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/commit") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_s", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		resp := toolCallResponse("", subagent.ToolExecuteCommand, `{"command":"ec`)
		resp.OutputTruncated = true
		return resp, nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusFailed || len(command.sessions) != 0 {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	for _, msg := range savedTranscript(t, engine) {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool {
			t.Fatalf("incomplete call was checkpointed natively: %+v", msg)
		}
	}
}

func TestRunSubagentLockDuringReservationSkipsModelCallAndReleasesHold(t *testing.T) {
	var released atomic.Int32
	var engine *Engine
	principal, err := security.NewPrincipal("qq", "u1")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/release") {
			released.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_l", Status: billing.StatusReleased, BalanceMinor: 5000}})
			return
		}
		// An administrator locks the user while the hold is being created.
		_ = engine.Security.Lock(principal, "test")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{ReservationID: "res_l", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 4000}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("must not be called"), nil
	}}
	engine, _ = newSubagentTestEngine(provider, &recordingSandbox{})
	engine.Security = security.NewController(t.TempDir())
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorPlatform: "qq", ActorUserID: "u1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	// The release runs in the background so it cannot hold the run slot.
	for deadline := time.Now().Add(2 * time.Second); released.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || report.Status != SubagentStatusFailed || provider.calls() != 0 || released.Load() != 1 {
		t.Fatalf("report = %+v err = %v calls = %d released = %d", report, err, provider.calls(), released.Load())
	}
}

func TestRunSubagentLockedPrincipalNeverTouchesSandbox(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("must not be called"), nil
	}}
	box := &recordingSandbox{}
	engine, _ := newSubagentTestEngine(provider, box)
	engine.Security = security.NewController(t.TempDir())
	principal, err := security.NewPrincipal("qq", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Security.Lock(principal, "test"); err != nil {
		t.Fatal(err)
	}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorPlatform: "qq", ActorUserID: "u1"})
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusFailed || len(box.commands) != 0 || provider.calls() != 0 {
		t.Fatalf("report = %+v err = %v commands = %d calls = %d", report, err, len(box.commands), provider.calls())
	}
}
