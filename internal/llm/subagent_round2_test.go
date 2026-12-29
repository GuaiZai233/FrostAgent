package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func blockInjectedResults(engine *Engine, t *testing.T) {
	engine.Security = security.NewController(t.TempDir())
	engine.Security.SetMode(security.ControlModeAggressive)
	engine.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult && strings.Contains(input.Content, "INJECTED") {
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelCritical}, nil
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
}

func TestRunSubagentResetDuringRunLeavesNoCheckpoint(t *testing.T) {
	var engine *Engine
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		// The session is reset while the run is still working.
		if err := engine.SessionManager.ResetSession("s1"); err != nil {
			return nil, err
		}
		return textResponse("ok"), nil
	}}
	engine, _ = newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SessionManager.GetOrCreate("s1")
	before := engine.sessionEpoch("s1")
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if before == engine.sessionEpoch("s1") {
		t.Fatal("fixture: reset did not change the session epoch")
	}
	if err != nil || report.Resumable {
		t.Fatalf("a run that outlived a reset was checkpointed: %+v err = %v", report, err)
	}
	if _, ok := engine.subagentRuns.take(subagentRunKey{session: "s1", owner: "u1", agent: subagent.Coder.Name, epoch: engine.sessionEpoch("s1")}, report.RunID, time.Now()); ok {
		t.Fatal("pre-reset transcript is resumable in the new epoch")
	}
}

func TestRunSubagentGatesWholeReportBeforeTruncation(t *testing.T) {
	long := strings.Repeat("正常输出", SubagentReportLimit) + "INJECTED"
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse(long), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	blockInjectedResults(engine, t)
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Resumable || strings.Contains(report.Report, "正常输出正常输出") {
		t.Fatalf("suffix beyond the display limit escaped the gate: resumable=%t", report.Resumable)
	}
}

func TestRunSubagentHonorsInstanceToolSwitch(t *testing.T) {
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	defer scope.Cancel()
	writer := newToggleTool(subagent.ToolWriteFile)
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolWriteFile, `{"path":"/sandbox/a","content":"x"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.Scope = scope
	engine.SubagentTools[subagent.ToolWriteFile] = writer
	if err := config.Update(DisabledToolsKey, `["sandbox_write_file"]`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"}); err != nil {
		t.Fatal(err)
	}
	if writer.runs.Load() != 0 {
		t.Fatal("DISABLED_TOOLS did not apply to a subagent-only tool")
	}
	for _, name := range subagentToolNames(provider.requestAt(0).Tools) {
		if name == subagent.ToolWriteFile {
			t.Fatal("disabled subagent-only tool was offered")
		}
	}
}

func TestRunSubagentRechecksToolAfterArgumentReview(t *testing.T) {
	reader := newToggleTool(subagent.ToolReadFile)
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolReadFile, `{"path":"/sandbox/a"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentTools[subagent.ToolReadFile] = reader
	engine.Security = security.NewController(t.TempDir())
	engine.Security.SetMode(security.ControlModeAggressive)
	engine.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolArgument {
			// Disabled while the arguments are under review.
			reader.enabled.Store(false)
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"}); err != nil {
		t.Fatal(err)
	}
	if reader.runs.Load() != 0 {
		t.Fatal("tool disabled during argument review was executed")
	}
}

// recordingArgsTool records the arguments each call receives.
type recordingArgsTool struct {
	*toggleTool
	args *atomic.Value
}

func (t recordingArgsTool) ExecuteContext(ctx context.Context, args string) (string, error) {
	prev, _ := t.args.Load().([]string)
	t.args.Store(append(append([]string(nil), prev...), args))
	return t.toggleTool.ExecuteContext(ctx, args)
}

func TestRunSubagentDefaultsCommandCwdToWorkDir(t *testing.T) {
	var gotArgs atomic.Value
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		switch call {
		case 0:
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"go run ."}`), nil
		case 1:
			return toolCallResponse("c2", subagent.ToolExecuteCommand, `{"command":"ls","cwd":"/sandbox/shared"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentTools[subagent.ToolExecuteCommand] = recordingArgsTool{toggleTool: newToggleTool(subagent.ToolExecuteCommand), args: &gotArgs}
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := gotArgs.Load().([]string)
	if len(calls) != 2 {
		t.Fatalf("calls = %v", calls)
	}
	var first, second struct{ Cwd string }
	_ = json.Unmarshal([]byte(calls[0]), &first)
	_ = json.Unmarshal([]byte(calls[1]), &second)
	if report.WorkDir == "" || first.Cwd != report.WorkDir || second.Cwd != "/sandbox/shared" {
		t.Fatalf("cwd defaults = %q / %q, work dir %q", first.Cwd, second.Cwd, report.WorkDir)
	}
}

func TestRunSubagentFailsClosedOnMalformedReservation(t *testing.T) {
	for name, body := range map[string]string{
		"empty data":          `{"data":{}}`,
		"reserved without id": `{"data":{"decision":"reserved","balance_minor":10}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
				return textResponse("unbilled"), nil
			}}
			engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
			engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
			engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
			ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})
			report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
			if err != nil || report.Status != SubagentStatusFailed || provider.calls() != 0 {
				t.Fatalf("report = %+v err = %v calls = %d", report, err, provider.calls())
			}
		})
	}
}

func TestRunSubagentClassifierRespectsRunTimeout(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentRunTimeout = 100 * time.Millisecond
	engine.Security = security.NewController(t.TempDir())
	engine.Security.SetMode(security.ControlModeAggressive)
	engine.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolArgument {
			select {
			case <-ctx.Done():
				return security.ClassificationResult{}, ctx.Err()
			case <-time.After(20 * time.Second):
			}
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	start := time.Now()
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("argument review outlived the run timeout: %s", elapsed)
	}
	if err != nil || report.Status != SubagentStatusPartial || len(command.sessions) != 0 {
		t.Fatalf("report = %+v err = %v executed = %d", report, err, len(command.sessions))
	}
}

func TestRunSubagentResumesLatestAfterInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(subagentCtx("s1", "u1"))
	tool := newToggleTool(subagent.ToolExecuteCommand)
	tool.run = func(toolCtx context.Context) (string, error) {
		cancel()
		<-toolCtx.Done()
		return "", toolCtx.Err()
	}
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"make"}`), nil
		}
		return textResponse("ok"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentTools[subagent.ToolExecuteCommand] = tool
	first, _ := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	tool.run = nil
	second, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: SubagentResumeLatest})
	if err != nil || second.Status != SubagentStatusOK || second.RunID != first.RunID {
		t.Fatalf("latest did not resume the interrupted run: %+v err = %v (first %s)", second, err, first.RunID)
	}
}

func TestRunSubagentTextOnlyRouteGetsNoTools(t *testing.T) {
	type chatInput struct {
		Model string
		Tools []json.RawMessage
	}
	requests := make(chan chatInput, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatInput
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case requests <- req:
		default:
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"代码如下"}}]}`))
	}))
	t.Cleanup(server.Close)
	router := newRoutedRouter(t, func(cfg *modelrouter.Configuration) {
		cfg.Endpoints[0].BaseURL = server.URL
		cfg.Models[0].Capabilities = []string{"text"}
		cfg.GlobalBindings[modelrouter.WorkloadSubagent] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "global"}
	})
	models := modeltest.Client(t, router)
	box := &recordingSandbox{}
	engine, _ := newSubagentTestEngine(models.Provider(modelservice.WorkloadSubagent, 2*time.Second), box)
	engine.Models = models
	ctx := WithRunContext(t.Context(), RunContext{SessionID: "fixture-session", ActorUserID: "fixture-actor", RouteSnapshot: models.Snapshot(t.Context())})
	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusOK || report.WorkDir != "" {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	select {
	case req := <-requests:
		if len(req.Tools) != 0 || len(box.commands) != 0 || req.Model != "global-upstream" {
			t.Fatalf("text-only route got %d tools, %d sandbox calls, model %q", len(req.Tools), len(box.commands), req.Model)
		}
	default:
		t.Fatal("subagent did not send a model request")
	}
}
