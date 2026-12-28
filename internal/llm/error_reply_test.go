package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestDialogueErrorsExposeOnlyTypeAndLookupUUID(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind string
	}{
		{&url.Error{Op: "Post", URL: "https://endpoint.invalid/secret", Err: errors.New("synthetic-secret")}, "网络请求失败"},
		{&openai.HTTPError{StatusCode: 401, Body: "https://endpoint.invalid/secret synthetic-secret"}, "Endpoint HTTP 401"},
		{fmt.Errorf("wrapped: %w", &openai.HTTPError{StatusCode: 400, Body: "https://endpoint.invalid/secret synthetic-secret"}), "Endpoint HTTP 400"},
		{&openai.HTTPError{StatusCode: 999, Body: "https://endpoint.invalid/secret synthetic-secret"}, "Endpoint 服务错误"},
		{modelservice.ErrNetwork, "网络请求失败"},
		{modelservice.ErrTemporary, "网络请求失败"},
		{modelservice.HTTPError{StatusCode: 429}, "Endpoint HTTP 429"},
		{context.DeadlineExceeded, "请求超时"},
		{context.Canceled, "请求已取消"},
		{errors.New("synthetic-secret"), "模型调用错误"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			store := logs.New("test", "test", 50)
			engine := &Engine{Scope: runtimescope.New(nil, nil, store), MaxIterations: 1, Provider: &failedDialogueProvider{err: tc.err}}
			result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, RunContext{SessionID: "synthetic-session"})
			assertReferencedError(t, store, result.Content, "LLM 响应失败："+tc.kind)
			if !result.LLMFailed || !errors.Is(result.Error, tc.err) || !strings.Contains(result.Content, tc.kind) || strings.Contains(result.Content, "synthetic-secret") || strings.Contains(result.Content, "endpoint.invalid") {
				t.Fatalf("unsafe error reply: %+v", result)
			}
			_, suffix, ok := strings.Cut(result.Content, " (Ref_ID: ")
			id := strings.TrimSuffix(suffix, ")")
			entry, found := store.FindError(id)
			if !ok || !found || !strings.Contains(entry.Content, tc.err.Error()) || entry.TraceID != "synthetic-session" {
				t.Fatalf("diagnostics missing: %+v", entry)
			}
		})
	}
}

func assertReferencedError(t *testing.T, store *logs.Store, reply, summary string) logs.LogEntry {
	t.Helper()
	prefix := "[FrostAgent 错误] " + summary + " (Ref_ID: "
	if !strings.HasPrefix(reply, prefix) || !strings.HasSuffix(reply, ")") || strings.ContainsAny(reply, "\r\n") {
		t.Fatalf("unexpected error format: %q", reply)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(reply, prefix), ")")
	if _, valid := logs.NormalizeErrorUUID(id); !valid {
		t.Fatalf("invalid error reference: %q", reply)
	}
	entry, found := store.FindError(id)
	if !found || !strings.HasPrefix(entry.Content, summary) {
		t.Fatalf("missing error diagnostics: %q, %+v", reply, entry)
	}
	return entry
}

func TestToolErrorsRetainDiagnosticsInOwningStore(t *testing.T) {
	const raw = "Post https://endpoint.invalid/private: synthetic-secret"
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint("missing=", missing), func(t *testing.T) {
			store := logs.New("tool-instance", "test", 100)
			tool := &structuredResultTool{staticTool: staticTool{name: "synthetic_tool"}, err: errors.New(raw)}
			registry := map[string]ToolExecutor{}
			if !missing {
				registry[tool.Name()] = tool
			}
			engine := &Engine{Scope: runtimescope.New(nil, nil, store), ToolRegistry: registry, MaxIterations: 2}
			calls := 0
			engine.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				calls++
				if calls == 1 {
					return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
				}
				for _, message := range req.Messages {
					if message.Role == core.RoleTool {
						return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
					}
				}
				return nil, errors.New("missing tool result")
			}}
			result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, RunContext{SessionID: "tool-session"})
			summary := "工具执行失败（执行结果未确认：先确认操作是否已生效，再决定是否重试）"
			if missing {
				summary = "工具调用失败：工具未找到（工具不可用：请从当前提供的工具中选择）"
			}
			entry := assertReferencedError(t, store, result.Content, summary)
			if strings.Contains(result.Content, "endpoint.invalid") || strings.Contains(result.Content, "synthetic-secret") || entry.TraceID != "tool-session" {
				t.Fatalf("unsafe or misplaced tool diagnostics: %+v", result)
			}
			if !missing && !strings.Contains(entry.Content, raw) {
				t.Fatalf("lost raw tool error: %+v", entry)
			}
			if _, found := logs.General.FindError(entry.ErrorUUID); found {
				t.Fatal("tool error crossed instance stores")
			}
		})
	}
}

func TestDeliveryErrorRetainsDiagnosticsInOwningStore(t *testing.T) {
	store := logs.New("delivery-instance", "test", 10)
	engine := &Engine{Scope: runtimescope.New(nil, nil, store)}
	raw := errors.New("Post https://endpoint.invalid/private: synthetic-secret")
	ctx := WithRunContext(engine.Context(), RunContext{SessionID: "delivery-session", SendHook: func(string) error { return raw }})
	reply, delivered, _ := dialogueServices{engine: engine}.deliverToolResult(ctx, "send_message", core.ToolExecutionResult{MessagePayload: "payload"}, "prepared")
	entry := assertReferencedError(t, store, reply, "消息发送失败（执行结果未确认：先确认操作是否已生效，再决定是否重试）")
	if delivered || !strings.Contains(entry.Content, raw.Error()) || strings.Contains(reply, "endpoint.invalid") {
		t.Fatalf("unsafe delivery failure: %s", reply)
	}
}

func TestRichImageDeliveryErrorsKeepAdapterDiagnosticsPrivate(t *testing.T) {
	const raw = `open C:\synthetic-account\Temp\frostagent-rich-image\rich-1.png: The system cannot find the path specified`
	for _, tc := range []struct {
		name    string
		blocked bool
	}{
		{name: "delivery failure"},
		{name: "security rejection", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			store := logs.New("delivery-visible", "test", 100)
			e.Scope = runtimescope.New(nil, nil, store)
			tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
				Content: "fixture-rendered-request", PlatformActionPayload: `{"action":"send","arguments":{}}`,
			}}
			e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
			calls := 0
			e.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				calls++
				if calls == 1 {
					return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
				}
				for _, message := range req.Messages {
					if message.Role == core.RoleTool {
						return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
					}
				}
				return nil, errors.New("missing tool result")
			}}
			if tc.blocked {
				e.Security = security.NewController(t.TempDir())
				e.Security.SetMode(security.ControlModeAggressive)
				e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
					if input.Stage == security.StageToolResult {
						return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelCritical}, nil
					}
					return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
				}})
			}
			run := mustRun(ctx)
			deliveries := 0
			run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
				deliveries++
				return core.PlatformActionResult{}, errors.New(raw)
			}
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			records, err := e.ToolHistory.Export(ctx)
			if err != nil || len(records) != 1 {
				t.Fatalf("archive missing: %v %v", records, err)
			}
			r := records[0]
			if tc.blocked {
				if deliveries != 0 || !strings.Contains(result.Content, "安全审查拦截") || strings.Contains(result.Content, "synthetic-account") {
					t.Fatalf("security isolation boundary regressed: deliveries=%d content=%q", deliveries, result.Content)
				}
				if !r.Restricted || r.ForModel().ResultRaw != "" || strings.Contains(r.ForModel().ModelResultRaw, "fixture-rendered-request") {
					t.Fatalf("blocked result escaped history quarantine: %+v", r)
				}
				return
			}
			if deliveries != 1 || strings.Contains(result.Content, "synthetic-account") || !strings.Contains(result.Content, "先确认操作是否已生效") || !strings.Contains(result.Content, "Ref_ID") {
				t.Fatalf("unexpected delivery diagnosis: deliveries=%d content=%q", deliveries, result.Content)
			}
			if visible := r.ForModel(); !r.Restricted || visible.ResultRaw != "" || visible.ModelResultRaw != result.Content {
				t.Fatalf("unexpected delivery history: %+v", r)
			}
			found := false
			for _, entry := range store.Snapshot() {
				if entry.Level == logs.ERROR && strings.Contains(entry.Content, raw) {
					found = true
				}
			}
			if !found {
				t.Fatal("delivery diagnostics missing from the owning log store")
			}
		})
	}
}

// deliveryDiagnosticEngine wires a visible send_rich_image tool whose prepared
// request passes inspection and whose PlatformActionHook returns hook(). It
// returns the engine, the run context, the owning log store, the delivery count
// and every result text handed to the security classifier.
func deliveryDiagnosticEngine(t *testing.T, hook func() (core.PlatformActionResult, error), classify func(security.ClassificationInput) security.ClassificationResult) (*Engine, context.Context, RunContext, *logs.Store, *int, *[]string) {
	t.Helper()
	e, ctx, _ := historyEngine(t)
	store := logs.New("delivery-inspected", "test", 100)
	e.Scope = runtimescope.New(nil, nil, store)
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
		Content: "fixture-rendered-request", PlatformActionPayload: `{"action":"send","arguments":{}}`,
	}}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	calls := 0
	e.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		if calls == 1 {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
		}
		for _, message := range req.Messages {
			if message.Role == core.RoleTool {
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
			}
		}
		return nil, errors.New("missing tool result")
	}}
	inspected := new([]string)
	e.Security = security.NewController(t.TempDir())
	e.Security.SetMode(security.ControlModeAggressive)
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult {
			*inspected = append(*inspected, input.Content)
		}
		return classify(input), nil
	}})
	run := mustRun(ctx)
	deliveries := new(int)
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		*deliveries++
		return hook()
	}
	return e, ctx, run, store, deliveries, inspected
}

// inspectedDeliveryText returns the delivery-produced result text the security
// classifier saw, and reports whether delivery produced any at all.
func inspectedDeliveryText(inspected *[]string) (string, bool) {
	if len(*inspected) < 2 {
		return "", false
	}
	return (*inspected)[len(*inspected)-1], true
}

// structuredDeliveryReceipt encodes a rejected delivery the way the OneBot
// adapter does: the acknowledgement error travels inside results[].error and the
// hook returns a nil Go error.
func structuredDeliveryReceipt(t *testing.T, errText string) string {
	t.Helper()
	receipt, err := json.Marshal(map[string]any{
		"ok":            false,
		"results":       []map[string]any{{"index": 0, "status": "rejected", "error": errText}},
		"retry_unknown": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(receipt)
}

// TestDeliveryTextIsInspectedBeforeRelease pins that text produced by
// PlatformActionHook after the prepared request already passed inspection still
// goes through the result security check — whether the hook reports the failure
// as a Go error or as structured content with a nil error (the OneBot adapter
// copies a rejected send into results[].error and returns nil). The hook runs,
// but rejected text is isolated and its record stays restricted instead of
// reaching the next provider request or ModelResultRaw.
func TestDeliveryTextIsInspectedBeforeRelease(t *testing.T) {
	const marker = "synthetic-delivery-diagnostic"
	const raw = marker + `: open C:\synthetic-account\Temp\frostagent-rich-image\rich-1.png: The system cannot find the path specified`
	structured := structuredDeliveryReceipt(t, marker)
	for _, tc := range []struct {
		name   string
		hook   func() (core.PlatformActionResult, error)
		logged bool
	}{
		{name: "hook error", logged: true, hook: func() (core.PlatformActionResult, error) {
			return core.PlatformActionResult{}, core.NewToolFailure(core.ToolUnknownOutcome, marker, errors.New(raw))
		}},
		{name: "structured content with nil error", hook: func() (core.PlatformActionResult, error) {
			return core.PlatformActionResult{Content: structured, Failed: true}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ctx, run, store, deliveries, inspected := deliveryDiagnosticEngine(t, tc.hook, func(input security.ClassificationInput) security.ClassificationResult {
				if strings.Contains(input.Content, marker) {
					return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelCritical}
				}
				return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}
			})
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			if *deliveries != 1 {
				t.Fatalf("prepared request must reach the hook before delivery fails: deliveries=%d", *deliveries)
			}
			deliveryText, ok := inspectedDeliveryText(inspected)
			if !ok || !strings.Contains(deliveryText, marker) {
				t.Fatalf("delivery text was released without result inspection: %v", *inspected)
			}
			if !strings.Contains(result.Content, "安全审查拦截") || strings.Contains(result.Content, marker) || strings.Contains(result.Content, "synthetic-account") {
				t.Fatalf("rejected delivery text escaped isolation: %q", result.Content)
			}
			records, err := e.ToolHistory.Export(ctx)
			if err != nil || len(records) != 1 {
				t.Fatalf("archive missing: %v %v", records, err)
			}
			r := records[0]
			if !r.Restricted || r.ForModel().ResultRaw != "" || strings.Contains(r.ModelResultRaw, marker) || strings.Contains(r.ForModel().ModelResultRaw, marker) {
				t.Fatalf("rejected delivery text escaped history quarantine: %+v", r)
			}
			if !tc.logged {
				return
			}
			found := false
			for _, entry := range store.Snapshot() {
				if entry.Level == logs.ERROR && strings.Contains(entry.Content, raw) {
					found = true
				}
			}
			if !found {
				t.Fatal("isolated diagnostic lost from the owning log store")
			}
		})
	}
}

// TestLongDeliveryTextStaysBounded pins that a permitted but oversized delivery
// text reaches the provider through the same bounded window as an execution
// error: the released body is truncated, the tail stays out of the live message
// and the history record, and the security check sees exactly that body.
func TestLongDeliveryTextStaysBounded(t *testing.T) {
	const tail = "LONG-DELIVERY-TAIL-MARKER"
	const suffix = "\n...(工具输出过长，已截断)"
	raw := strings.Repeat("x", 200*1024) + tail
	structured := structuredDeliveryReceipt(t, raw)
	for _, tc := range []struct {
		name string
		hook func() (core.PlatformActionResult, error)
	}{
		{name: "structured content with nil error", hook: func() (core.PlatformActionResult, error) {
			return core.PlatformActionResult{Content: structured, Failed: true}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ctx, run, _, deliveries, inspected := deliveryDiagnosticEngine(t, tc.hook, func(security.ClassificationInput) security.ClassificationResult {
				return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}
			})
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			if *deliveries != 1 {
				t.Fatalf("deliveries=%d", *deliveries)
			}
			records, err := e.ToolHistory.Export(ctx)
			if err != nil || len(records) != 1 {
				t.Fatalf("archive missing: %v %v", records, err)
			}
			r := records[0]
			body := strings.TrimSuffix(result.Content, "\n(ref_id: "+r.RefID+")")
			if !strings.Contains(body, "已截断") || strings.Contains(body, tail) || len(body) > MaxToolOutputBytes+len(suffix) {
				t.Fatalf("long delivery text escaped the live window bound: len=%d", len(body))
			}
			deliveryText, ok := inspectedDeliveryText(inspected)
			if !ok || deliveryText != body {
				t.Fatalf("security check must see exactly the released body: inspected=%d body=%d", len(deliveryText), len(body))
			}
			if !r.Restricted || !strings.Contains(r.ModelResultRaw, "已截断") || strings.Contains(r.ModelResultRaw, tail) || strings.Contains(r.ForModel().ModelResultRaw, tail) {
				t.Fatalf("long delivery text tail leaked into history: %+v", r)
			}
		})
	}
}

func TestCancelledTurnStopsPreDeliveryInspection(t *testing.T) {
	const marker = "synthetic-prepared-request"
	const waitLimit = 5 * time.Second
	e, ctx, _ := historyEngine(t)
	e.Scope = runtimescope.New(nil, nil, logs.New("pre-delivery-cancel", "test", 100))
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
		Content: marker, PlatformActionPayload: `{"action":"send","arguments":{}}`,
	}}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	e.MaxIterations = 1
	e.Provider = &mockMultiStepProvider{chatFunc: func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{
			{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}},
		}}}, nil
	}}

	started := make(chan struct{})
	var inspectionErr error
	e.Security = security.NewController(t.TempDir())
	e.Security.SetMode(security.ControlModeAggressive)
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(classifyCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage != security.StageToolResult || !strings.Contains(input.Content, marker) {
			return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
		}
		close(started)
		select {
		case <-classifyCtx.Done():
			inspectionErr = classifyCtx.Err()
		case <-t.Context().Done():
			// Release a classifier with the wrong context before fixture cleanup.
			return security.ClassificationResult{}, t.Context().Err()
		}
		return security.ClassificationResult{}, inspectionErr
	}})

	session := &SessionContext{}
	run := mustRun(ctx)
	run.Turn = session.ReserveSequenceTurn("fixture-sender", false, false)
	delivered := make(chan struct{}, 1)
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		delivered <- struct{}{}
		return core.PlatformActionResult{}, nil
	}
	var result AgentRunResult
	done := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(waitLimit):
			t.Error("turn did not exit after test cleanup canceled the classifier")
		}
	})
	go func() {
		defer close(done)
		defer run.Turn.Done()
		result = e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("turn returned before pre-delivery inspection started: %+v", result)
	case <-time.After(waitLimit):
		t.Fatal("pre-delivery inspection never started")
	}

	next := session.ReserveSequenceTurn("fixture-sender", true, false)
	defer next.Done()
	select {
	case <-done:
		if !errors.Is(result.Error, context.Canceled) || !errors.Is(inspectionErr, context.Canceled) {
			t.Fatalf("turn error = %v, classifier error = %v; want context.Canceled", result.Error, inspectionErr)
		}
	case <-time.After(waitLimit):
		t.Fatal("cancelled turn waited for pre-delivery inspection instead of exiting")
	}
	select {
	case <-delivered:
		t.Fatal("platform action was delivered after cancellation during inspection")
	default:
	}
}

// TestCancelledTurnStopsReceiptInspection pins that the post-receipt security
// check follows the turn's cancellation: a turn cancelled while the classifier
// inspects delivery text must exit promptly instead of waiting out the
// classifier timeout and holding the next turn in the sequence.
func TestCancelledTurnStopsReceiptInspection(t *testing.T) {
	const marker = "synthetic-receipt-text"
	e, ctx, _ := historyEngine(t)
	store := logs.New("delivery-cancel", "test", 100)
	e.Scope = runtimescope.New(nil, nil, store)
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
		Content: "fixture-rendered-request", PlatformActionPayload: `{"action":"send","arguments":{}}`,
	}}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	calls := 0
	e.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		if calls == 1 {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
		}
		for _, message := range req.Messages {
			if message.Role == core.RoleTool {
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
			}
		}
		return nil, errors.New("missing tool result")
	}}
	started := make(chan struct{}, 1)
	observed := make(chan struct{}, 1)
	e.Security = security.NewController(t.TempDir())
	e.Security.SetMode(security.ControlModeAggressive)
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(classifyCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage != security.StageToolResult || !strings.Contains(input.Content, marker) {
			return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-classifyCtx.Done():
			select {
			case observed <- struct{}{}:
			default:
			}
			return security.ClassificationResult{}, classifyCtx.Err()
		case <-time.After(30 * time.Second):
			return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
		}
	}})
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := mustRun(ctx)
	run.Context = runCtx
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		return core.PlatformActionResult{Content: structuredDeliveryReceipt(t, marker)}, nil
	}
	done := make(chan AgentRunResult, 1)
	go func() { done <- e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("receipt inspection never started")
	}
	cancel()
	select {
	case result := <-done:
		if !errors.Is(result.Error, context.Canceled) {
			t.Fatalf("cancelled turn must report cancellation: %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled turn waited for the classifier instead of exiting")
	}
	if len(observed) != 1 {
		t.Fatal("classifier never observed the turn cancellation")
	}
}

// TestCancelledTurnDoesNotWaitForAuditStorage pins that a turn cancelled during
// receipt inspection returns without waiting for audit storage: the SQL audit
// writer begins its transaction on a single-connection database, so a cancelled
// turn must stop waiting and abandon the record instead of writing it later,
// when it could outlive a restore or an instance deletion. The receipt stays
// quarantined in the tool history.
func TestCancelledTurnDoesNotWaitForAuditStorage(t *testing.T) {
	const marker = "synthetic-receipt-audit"
	e, ctx, _ := historyEngine(t)
	store := logs.New("delivery-audit", "test", 100)
	e.Scope = runtimescope.New(nil, nil, store)
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
		Content: "fixture-rendered-request", PlatformActionPayload: `{"action":"send","arguments":{}}`,
	}}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	calls := 0
	e.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		if calls == 1 {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
		}
		for _, message := range req.Messages {
			if message.Role == core.RoleTool {
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
			}
		}
		return nil, errors.New("missing tool result")
	}}
	auditDB, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auditDB.Close() })
	e.Security = security.NewControllerSQL(auditDB)
	e.Security.SetMode(security.ControlModeAggressive)
	started := make(chan struct{}, 1)
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(classifyCtx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage != security.StageToolResult || !strings.Contains(input.Content, marker) {
			return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-classifyCtx.Done()
		return security.ClassificationResult{}, classifyCtx.Err()
	}})
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := mustRun(ctx)
	run.Context = runCtx
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		return core.PlatformActionResult{Content: structuredDeliveryReceipt(t, marker)}, nil
	}
	done := make(chan AgentRunResult, 1)
	go func() { done <- e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("receipt inspection never started")
	}
	tx, err := auditDB.SQL.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case result := <-done:
		if !errors.Is(result.Error, context.Canceled) {
			t.Fatalf("cancelled turn must report cancellation: %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled turn waited for audit storage instead of exiting")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// The cancelled evaluation abandons its audit write: nothing may appear
	// once the single connection frees up.
	time.Sleep(300 * time.Millisecond)
	events, err := e.Security.Audit.List(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("cancelled evaluation wrote a late audit record: %+v", events)
	}
	records, err := e.ToolHistory.Export(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("archive missing: %v %v", records, err)
	}
	if !records[0].Restricted || records[0].State == "complete" {
		t.Fatalf("cancelled receipt escaped history quarantine: %+v", records[0])
	}
}

// TestCancelledTurnAbandonsQueuedAuditAppend pins that a decision reached while
// the turn is still live does not hold the turn after cancellation: the
// classifier returns a filter decision, the audit append queues behind the held
// SQL connection, and the cancelled turn must exit with context.Canceled before
// that connection is released. The receipt stays quarantined in history and the
// abandoned audit write must not appear once the connection frees up.
func TestCancelledTurnAbandonsQueuedAuditAppend(t *testing.T) {
	const marker = "synthetic-receipt-append"
	e, ctx, _ := historyEngine(t)
	store := logs.New("delivery-append", "test", 100)
	e.Scope = runtimescope.New(nil, nil, store)
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, output: core.ToolExecutionResult{
		Content: "fixture-rendered-request", PlatformActionPayload: `{"action":"send","arguments":{}}`,
	}}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	calls := 0
	e.Provider = &mockMultiStepProvider{chatFunc: func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		if calls == 1 {
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: "{}"}}}}}, nil
		}
		for _, message := range req.Messages {
			if message.Role == core.RoleTool {
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: message.Content}}, nil
			}
		}
		return nil, errors.New("missing tool result")
	}}
	auditDB, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auditDB.Close() })
	e.Security = security.NewControllerSQL(auditDB)
	e.Security.SetMode(security.ControlModeAggressive)
	classifierEntered := make(chan struct{}, 1)
	releaseClassifier := make(chan struct{})
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage != security.StageToolResult || !strings.Contains(input.Content, marker) {
			return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
		}
		select {
		case classifierEntered <- struct{}{}:
		default:
		}
		select {
		case <-releaseClassifier:
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelHigh}, nil
		case <-ctx.Done():
			return security.ClassificationResult{}, ctx.Err()
		}
	}})
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := mustRun(ctx)
	run.Context = runCtx
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		return core.PlatformActionResult{Content: structuredDeliveryReceipt(t, marker)}, nil
	}
	done := make(chan AgentRunResult, 1)
	go func() { done <- e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, run) }()
	select {
	case <-classifierEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("receipt inspection never started")
	}
	pool, ok := auditDB.SQL.(*sql.DB)
	if !ok {
		t.Fatal("expected a live SQL connection pool")
	}
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 10*time.Second)
	defer stopWaiting()
	conn, err := pool.Conn(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The classifier has passed the access lookup. Hold the sole connection
	// until the audit append has queued and the cancelled turn has returned.
	waitCount := pool.Stats().WaitCount
	close(releaseClassifier)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for pool.Stats().WaitCount == waitCount {
		select {
		case <-ticker.C:
		case result := <-done:
			t.Fatalf("turn returned before the audit append queued: %+v", result)
		case <-waitCtx.Done():
			t.Fatal("audit append did not wait for the SQL connection")
		}
	}
	cancel()
	select {
	case result := <-done:
		if !errors.Is(result.Error, context.Canceled) {
			t.Fatalf("cancelled turn must report cancellation: %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled turn waited for audit storage instead of exiting")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	checkCtx, stopChecking := context.WithTimeout(t.Context(), 10*time.Second)
	defer stopChecking()
	events, err := e.Security.Audit.Query(checkCtx, security.AuditQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("cancelled evaluation wrote a late audit record: %+v", events)
	}
	records, err := e.ToolHistory.Export(checkCtx)
	if err != nil || len(records) != 1 {
		t.Fatalf("archive missing: %v %v", records, err)
	}
	if !records[0].Restricted || records[0].State == "complete" {
		t.Fatalf("cancelled receipt escaped history quarantine: %+v", records[0])
	}
}

func TestVisionFailuresKeepLegacyFallbackAndInteractiveDiagnostics(t *testing.T) {
	store := logs.New("vision-instance", "test", 10)
	scope := runtimescope.New(nil, nil, store)
	raw := errors.New("Post https://endpoint.invalid/private: synthetic-secret")
	provider := &failedDialogueProvider{err: raw}
	if got := CallVisionModel(scope.Context(), provider, core.RouteContext{}, "[]"); got != "" {
		t.Fatalf("legacy vision fallback changed: %q", got)
	}
	_, err := CallVisionModelWithError(scope.Context(), provider, core.RouteContext{}, "[]")
	if !errors.Is(err, raw) {
		t.Fatalf("interactive caller lost vision diagnostics: %v", err)
	}
	providerOK := &staticProvider{response: &core.ChatResponse{Message: core.ChatMessage{Content: "synthetic description"}}}
	if got := CallVisionModel(scope.Context(), providerOK, core.RouteContext{}, "[]"); got != "synthetic description" {
		t.Fatalf("successful vision description changed: %q", got)
	}
}

func TestStickerPairFailuresNeverDeliverAndKeepReferences(t *testing.T) {
	const raw = "Post https://endpoint.invalid/private: synthetic-secret"
	for _, tc := range []struct {
		name, summary, diagnostic string
		stage                     security.WatchdogStage
		policy                    bool
	}{
		{name: "missing", summary: "工具调用失败：工具未找到（工具不可用：请从当前提供的工具中选择）", diagnostic: "send_message"},
		{name: "execution", summary: "工具执行失败（执行结果未确认：先确认操作是否已生效，再决定是否重试）", diagnostic: raw},
		{name: "oversize", summary: "工具执行失败：工具结果过大，配对消息未发送"},
		{name: "invalid pair", summary: "配对消息发送失败：消息无效", diagnostic: "文字消息无效"},
		{name: "argument failure", summary: "安全审查失败：服务暂时不可用，该工具调用已被阻止", stage: security.StageToolArgument, diagnostic: "eval_id="},
		{name: "argument block", summary: "安全审查拦截：该工具调用已被阻止", stage: security.StageToolArgument, policy: true, diagnostic: "eval_id="},
		{name: "result failure", summary: "安全审查失败：服务暂时不可用，外部工具结果已隔离", stage: security.StageToolResult, diagnostic: "eval_id="},
		{name: "result block", summary: "安全审查拦截：外部工具结果已隔离", stage: security.StageToolResult, policy: true, diagnostic: "eval_id="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := logs.New("pair-instance", "test", 30)
			engine := &Engine{Scope: runtimescope.New(nil, nil, store), ToolRegistry: map[string]ToolExecutor{}}
			output := core.ToolExecutionResult{Content: "prepared", MessagePayload: `{"messages":[{"type":"plain","text":"synthetic"}]}`}
			textTool := &structuredResultTool{staticTool: staticTool{name: "send_message"}, output: output}
			stickerTool := &structuredResultTool{staticTool: staticTool{name: "send_sticker"}, output: output}
			switch tc.name {
			case "execution":
				textTool.err = errors.New(raw)
			case "oversize":
				textTool.output.Content = strings.Repeat("x", MaxToolOutputBytes+1)
			case "invalid pair":
				textTool.output.MessagePayload = "invalid"
			}
			if tc.name != "missing" {
				engine.ToolRegistry[textTool.Name()] = textTool
			}
			engine.ToolRegistry[stickerTool.Name()] = stickerTool
			if tc.stage != "" {
				engine.Security = security.NewController(t.TempDir())
				engine.Security.SetMode(security.ControlModeAggressive)
				engine.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
					if input.Stage != tc.stage {
						return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
					}
					if !tc.policy {
						return security.ClassificationResult{}, errors.New(raw)
					}
					return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelCritical}, nil
				}})
			}
			deliveries := 0
			run := RunContext{SessionID: "pair-session", ActorPlatform: "test", ActorUserID: "synthetic-actor", SendHook: func(string) error { deliveries++; return nil }}
			call := func(name string) ToolCall { return ToolCall{Function: ToolCallFunction{Name: name, Arguments: "{}"}} }
			request, _ := engine.dialogueTools(WithRunContext(engine.Context(), run), engine.requestRegistry())
			textResult, _, err := dialogueServices{engine: engine}.deliverStickerPair(request, &run, call("send_message"), call("send_sticker"))
			if err != nil {
				t.Fatal(err)
			}
			reply := contentToText(textResult.Content)
			entry := assertReferencedError(t, store, reply, tc.summary)
			if deliveries != 0 || strings.Contains(reply, "endpoint.invalid") || !strings.Contains(entry.Content, tc.diagnostic) {
				t.Fatalf("unsafe pair failure: delivered=%d reply=%q diagnostic=%+v", deliveries, reply, entry)
			}
		})
	}
}
