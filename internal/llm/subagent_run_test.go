package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

// scriptedSubagentProvider answers each call with reply(callIndex, request).
type scriptedSubagentProvider struct {
	mu       sync.Mutex
	requests []core.ChatRequest
	reply    func(ctx context.Context, call int, req core.ChatRequest) (*core.ChatResponse, error)
}

func (p *scriptedSubagentProvider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	p.mu.Lock()
	call := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return p.reply(ctx, call, req)
}

func (p *scriptedSubagentProvider) requestAt(i int) core.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[i]
}

func (p *scriptedSubagentProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func textResponse(text string) *core.ChatResponse {
	return &core.ChatResponse{
		Message: core.ChatMessage{Role: core.RoleAssistant, Content: text},
		Usage:   &core.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
}

func toolCallResponse(id, name, args string) *core.ChatResponse {
	return &core.ChatResponse{
		Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
			ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args},
		}}},
		Usage: &core.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
}

// recordingSandbox accepts every command and records it.
type recordingSandbox struct {
	mu       sync.Mutex
	commands []sandbox.ExecRequest
	err      error
}

func (s *recordingSandbox) Exec(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, req)
	if s.err != nil {
		return sandbox.ExecResult{}, s.err
	}
	zero := 0
	return sandbox.ExecResult{ExitCode: &zero}, nil
}
func (s *recordingSandbox) Release(context.Context, string) error { return nil }
func (s *recordingSandbox) Health(context.Context) error          { return nil }

// fakeCommandTool stands in for execute_command and records the session it saw.
type fakeCommandTool struct {
	mu       sync.Mutex
	sessions []string
	output   string
}

func (t *fakeCommandTool) Name() string               { return subagent.ToolExecuteCommand }
func (t *fakeCommandTool) Description() string        { return "run a command" }
func (t *fakeCommandTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (t *fakeCommandTool) Execute(args string) (string, error) {
	return t.ExecuteContext(context.Background(), args)
}
func (t *fakeCommandTool) ExecuteContext(ctx context.Context, _ string) (string, error) {
	run, _ := RunContextFromContext(ctx)
	t.mu.Lock()
	t.sessions = append(t.sessions, run.SessionID)
	t.mu.Unlock()
	if t.output != "" {
		return t.output, nil
	}
	return `{"stdout":"ok","stderr":"","exit_code":0,"timed_out":false}`, nil
}

// blockedMainTool is a main-model tool the subagent must not reach.
type blockedMainTool struct{ name string }

func (t blockedMainTool) Name() string                   { return t.name }
func (t blockedMainTool) Description() string            { return t.name }
func (t blockedMainTool) Parameters() map[string]any     { return map[string]any{"type": "object"} }
func (t blockedMainTool) Execute(string) (string, error) { return "should not run", nil }

func newSubagentTestEngine(provider core.LLMProvider, box sandbox.Backend) (*Engine, *fakeCommandTool) {
	command := &fakeCommandTool{}
	engine := &Engine{
		ToolRegistry: map[string]ToolExecutor{
			command.Name():   command,
			"send_message":   blockedMainTool{name: "send_message"},
			SubagentToolName: blockedMainTool{name: SubagentToolName},
		},
		SubagentTools:    map[string]ToolExecutor{},
		SubagentProvider: provider,
		ModelName:        "subagent-test-model",
		SessionManager:   NewSessionManager(),
	}
	if box != nil {
		engine.SandboxBackend = box
	}
	return engine, command
}

func subagentCtx(session, actor string) context.Context {
	return WithRunContext(context.Background(), RunContext{SessionID: session, ActorUserID: actor})
}

func subagentToolNames(tools []core.Tool) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	return names
}

func TestRunSubagentRunsToolLoopAndReports(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"go run ."}`), nil
		}
		return textResponse("## 结果\n完成"), nil
	}}
	box := &recordingSandbox{}
	engine, command := newSubagentTestEngine(provider, box)

	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "写一个 hello world", Context: "用 Go"})
	if err != nil {
		t.Fatalf("RunSubagent error: %v", err)
	}
	if report.Status != SubagentStatusOK || !strings.Contains(report.Report, "完成") {
		t.Fatalf("report = %+v, want ok with final text", report)
	}
	if !strings.HasPrefix(report.WorkDir, subagentWorkRoot+"/sa_") || report.Iterations != 2 {
		t.Fatalf("work dir %q iterations %d", report.WorkDir, report.Iterations)
	}
	if len(report.Steps) != 1 || !report.Steps[0].OK || report.Steps[0].ExitCode == nil || *report.Steps[0].ExitCode != 0 {
		t.Fatalf("steps = %+v", report.Steps)
	}
	if len(box.commands) == 0 || !strings.Contains(box.commands[0].Command, report.WorkDir) || box.commands[0].SessionID != "s1" {
		t.Fatalf("work dir was not prepared in the session sandbox: %+v", box.commands)
	}
	if len(command.sessions) != 1 || command.sessions[0] != "s1" {
		t.Fatalf("tool did not run in the parent session: %v", command.sessions)
	}
	first := provider.requestAt(0)
	if got := subagentToolNames(first.Tools); len(got) != 1 || got[0] != subagent.ToolExecuteCommand {
		t.Fatalf("offered tools = %v, want only the whitelisted execute_command", got)
	}
	if first.UsageModule != "subagent" || first.Model != "subagent-test-model" {
		t.Fatalf("request usage module %q model %q", first.UsageModule, first.Model)
	}
	system, _ := first.Messages[0].Content.(string)
	if !strings.Contains(system, report.WorkDir) || !strings.Contains(first.Messages[1].Content.(string), "用 Go") {
		t.Fatalf("prompt lacks run facts or context: %q / %v", system, first.Messages[1].Content)
	}
	second := provider.requestAt(1)
	last := second.Messages[len(second.Messages)-1]
	if last.Role != core.RoleTool || last.ToolCallID != "c1" {
		t.Fatalf("tool result not fed back: %+v", last)
	}
	if report.TotalTokens != 30 {
		t.Fatalf("total tokens = %d, want 30", report.TotalTokens)
	}
}

func TestRunSubagentRejectsToolsOutsideWhitelist(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", "send_message", `{"text":"hi"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Steps) != 1 || report.Steps[0].OK {
		t.Fatalf("steps = %+v, want one rejected call", report.Steps)
	}
	result := provider.requestAt(1).Messages
	if content, _ := result[len(result)-1].Content.(string); !strings.Contains(content, "无权使用") {
		t.Fatalf("rejection not reported to the subagent: %q", content)
	}
}

func TestRunSubagentForcesReportAtIterationLimit(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, req core.ChatRequest) (*core.ChatResponse, error) {
		if req.ToolChoice == "none" {
			return textResponse("进展汇报"), nil
		}
		return toolCallResponse("c"+string(rune('a'+call)), subagent.ToolExecuteCommand, `{"command":"true"}`), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentMaxIterations = 3
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != SubagentStatusPartial || report.Report != "进展汇报" || report.Iterations != 3 {
		t.Fatalf("report = %+v", report)
	}
	final := provider.requestAt(2)
	// The definitions stay for endpoints that require them with tool history;
	// tool selection is switched off instead.
	if final.ToolChoice != "none" || len(final.Tools) == 0 {
		t.Fatalf("final turn tool_choice = %q, tools = %v", final.ToolChoice, subagentToolNames(final.Tools))
	}
	if content, _ := final.Messages[len(final.Messages)-1].Content.(string); content != subagentFinalTurnNotice {
		t.Fatalf("final turn notice missing: %q", content)
	}
}

func TestRunSubagentTimeoutReturnsPartial(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(ctx context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			resp := toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`)
			resp.Message.Content = "先跑一下"
			return resp, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentRunTimeout = 100 * time.Millisecond
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil {
		t.Fatalf("timeout must not be reported as cancellation: %v", err)
	}
	if report.Status != SubagentStatusPartial || !strings.Contains(report.Report, "超时") || !strings.Contains(report.Report, "先跑一下") {
		t.Fatalf("report = %+v", report)
	}
}

func TestRunSubagentParentCancelReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(subagentCtx("s1", "u1"))
	provider := &scriptedSubagentProvider{reply: func(ctx context.Context, _ int, _ core.ChatRequest) (*core.ChatResponse, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	if _, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRunSubagentWithoutSandboxUsesTextOnlyPrompt(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("代码如下"), nil
	}}
	for name, box := range map[string]sandbox.Backend{
		"no backend":       nil,
		"sandbox disabled": &recordingSandbox{err: sandbox.ErrSandboxDisabled},
	} {
		t.Run(name, func(t *testing.T) {
			engine, _ := newSubagentTestEngine(provider, box)
			report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
			if err != nil || report.Status != SubagentStatusOK || report.WorkDir != "" {
				t.Fatalf("report = %+v err = %v", report, err)
			}
			req := provider.requestAt(provider.calls() - 1)
			if len(req.Tools) != 0 {
				t.Fatalf("sandbox tools offered without a sandbox: %v", subagentToolNames(req.Tools))
			}
			if system, _ := req.Messages[0].Content.(string); !strings.Contains(system, "沙箱不可用") {
				t.Fatalf("text-only prompt not used: %q", system)
			}
		})
	}
}

func TestRunSubagentResumeContinuesTranscript(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse([]string{"第一版", "第二版"}[min(call, 1)]), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	first, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "写个脚本"})
	if err != nil || !first.Resumable {
		t.Fatalf("first run = %+v err = %v", first, err)
	}

	// Another user in the same session cannot resume it.
	other, _ := engine.RunSubagent(subagentCtx("s1", "u2"), subagent.Coder, SubagentTask{Task: "改一下", ResumeRunID: first.RunID})
	if other.Status != SubagentStatusFailed || provider.calls() != 1 {
		t.Fatalf("foreign resume = %+v calls %d", other, provider.calls())
	}

	second, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "加上参数解析", ResumeRunID: first.RunID})
	if err != nil || second.Status != SubagentStatusOK || second.RunID != first.RunID || second.WorkDir != first.WorkDir {
		t.Fatalf("resumed run = %+v err = %v", second, err)
	}
	msgs := provider.requestAt(1).Messages
	if len(msgs) != 4 || msgs[2].Content != "第一版" || !strings.Contains(msgs[3].Content.(string), "加上参数解析") {
		t.Fatalf("resumed transcript = %+v", msgs)
	}
}

func TestRunSubagentMockAndTempChatAreNotResumable(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("ok"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	for name, run := range map[string]RunContext{
		"mock":     {SessionID: "s1", Mock: true},
		"tempchat": {SessionID: "s1", TempChat: &TempChat{}},
	} {
		report, err := engine.RunSubagent(WithRunContext(context.Background(), run), subagent.Coder, SubagentTask{Task: "x"})
		if err != nil || report.Resumable {
			t.Fatalf("%s: report = %+v err = %v", name, report, err)
		}
	}
}

func TestRunSubagentUnavailableProvider(t *testing.T) {
	engine, _ := newSubagentTestEngine(nil, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusFailed || !strings.Contains(report.Report, "不要再调用") {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	if err := engine.InstallTools([]ToolExecutor{newToggleTool("send_message"), newToggleTool(SubagentToolName)}, nil); err != nil {
		t.Fatal(err)
	}
	tools := func(run RunContext) []core.Tool {
		_, defs := engine.dialogueTools(WithRunContext(t.Context(), run), engine.requestRegistry())
		return defs
	}
	if got := subagentToolNames(tools(RunContext{})); len(got) != 1 || got[0] != "send_message" {
		t.Fatalf("filtered tools = %v", got)
	}
	engine.SubagentProvider = &scriptedSubagentProvider{}
	if got := tools(RunContext{}); len(got) != 1 {
		t.Fatalf("subagent tool was shown without a completion hook: %v", subagentToolNames(got))
	}
	run := RunContext{SubagentCompletion: func(context.Context, SubagentTicket, SubagentReport, *BillingRunState) {}}
	if got := tools(run); len(got) != 2 {
		t.Fatalf("available subagent tool was hidden: %v", subagentToolNames(got))
	}
}

func TestRunSubagentBillsEachModelCall(t *testing.T) {
	var mu sync.Mutex
	reserves, commits := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/billing/llm/reservations" && r.Method == http.MethodPost:
			reserves++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
				ReservationID: "res_sub", Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000,
			}})
		case strings.HasSuffix(r.URL.Path, "/commit"):
			commits++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
				ReservationID: "res_sub", Status: billing.StatusCommitted, BalanceMinor: 4900,
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	state := &BillingRunState{ExternalID: "10001", BillingActive: true}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", Billing: state})

	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusOK {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	if !state.Wait(context.Background()) {
		t.Fatal("billing did not settle")
	}
	mu.Lock()
	defer mu.Unlock()
	if reserves != 2 || commits != 2 {
		t.Fatalf("reserves=%d commits=%d, want 2 each", reserves, commits)
	}
	if usage := state.Usage(); usage.TotalTokens != 30 {
		t.Fatalf("run usage = %+v, want subagent tokens added", usage)
	}
}

func TestRunSubagentStopsWhenFundsRunOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Decision: billing.DecisionInsufficient, BalanceMinor: 0}})
	}))
	defer server.Close()
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("should not be called"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.BillingClient = billing.NewClient(server.URL, "test-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", Billing: &BillingRunState{ExternalID: "10001", BillingActive: true}})

	report, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusFailed || !strings.Contains(report.Report, "余额不足") || provider.calls() != 0 {
		t.Fatalf("report = %+v err = %v calls = %d", report, err, provider.calls())
	}
}

func TestSubagentRunStoreLimits(t *testing.T) {
	var store subagentRunStore
	now := time.Now()
	msgs := []core.ChatMessage{{Role: core.RoleUser, Content: "x"}}
	for i := 0; i < subagentResumePerSession+2; i++ {
		if !store.put("s1", subagentSavedRun{runID: "r" + string(rune('0'+i)), agent: "Coder", messages: msgs}, now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("put %d rejected", i)
		}
	}
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "", agent: "Coder"}, "r0", now); ok {
		t.Fatal("oldest run should be evicted beyond the per-session limit")
	}
	last := "r" + string(rune('0'+subagentResumePerSession+1))
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "", agent: "Reviewer"}, last, now); ok {
		t.Fatal("a run must not be resumed by another agent")
	}
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "", agent: "Coder"}, last, now); !ok {
		t.Fatal("newest run should be resumable")
	}
	if _, ok := store.take(subagentRunKey{session: "s1", owner: "", agent: "Coder"}, last, now); ok {
		t.Fatal("a run can be taken only once")
	}

	store.put("s2", subagentSavedRun{runID: "old", agent: "Coder", messages: msgs}, now)
	if _, ok := store.take(subagentRunKey{session: "s2", owner: "", agent: "Coder"}, "old", now.Add(subagentResumeTTL+time.Second)); ok {
		t.Fatal("expired run should not be resumable")
	}

	big := []core.ChatMessage{{Role: core.RoleTool, Content: strings.Repeat("a", subagentResumeMaxBytes)}}
	if store.put("s3", subagentSavedRun{runID: "big", agent: "Coder", messages: big}, now) {
		t.Fatal("oversized transcript should not be stored")
	}
}
