package llm

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

func historyEngine(t *testing.T) (*Engine, context.Context, *storage.DB) {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "fixture-instance", Name: "Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	e := &Engine{ToolHistory: toolhistory.NewStore(db, "fixture-instance")}
	return e, WithRunContext(ctx, RunContext{ActorPlatform: "qq", ActorUserID: "fixture-actor", MemorySource: memory.GroupMessage{MessageID: "fixture-source"}}), db
}

func TestToolHistoryKeepsUntruncatedOriginalAndDeliveryResult(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	raw := strings.Repeat("原", MaxToolOutputBytes)
	tool := &structuredResultTool{staticTool: staticTool{name: "fixture_tool"}, output: core.ToolExecutionResult{Content: raw, RawResult: `{"content":[{"type":"image","data":"AQID"}]}`}}
	output, err := e.executeRecordedTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	content, err := e.finishToolHistory(ctx, output, "confirmed delivery", false)
	if err != nil {
		t.Fatal(err)
	}
	scope, _ := ToolHistoryScope(mustRun(ctx))
	record, err := e.ToolHistory.Read(ctx, scope, output.HistoryRefID)
	if err != nil || record.ResultRaw != raw || record.MCPResultRaw != tool.output.RawResult || record.ModelResultRaw != content || record.State != "complete" {
		t.Fatalf("archive changed execution/delivery result: %+v %v", record, err)
	}
}

func mustRun(ctx context.Context) RunContext { run, _ := RunContextFromContext(ctx); return run }

func TestToolHistoryKeepsEachResultUpTo128KiBInSameTurn(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	const limit = 128 * 1024
	first := &staticTool{name: "fixture_first", result: strings.Repeat("a", limit)}
	prefix := strings.Repeat("b", limit-1)
	second := &staticTool{name: "fixture_second", result: prefix + "界tail"}
	e.ToolRegistry = map[string]ToolExecutor{first.Name(): first, second.Name(): second}
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		switch call {
		case 0:
			return toolCallResponse("first", first.Name(), `{}`), nil
		case 1:
			return toolCallResponse("second", second.Name(), `{}`), nil
		default:
			return textResponse("done"), nil
		}
	}}
	e.Provider, e.MaxIterations = provider, 3
	result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, mustRun(ctx))
	if result.Error != nil || provider.calls() != 3 {
		t.Fatalf("calls=%d err=%v", provider.calls(), result.Error)
	}
	bodies := map[string]string{}
	for _, msg := range provider.requestAt(2).Messages {
		if msg.Role != core.RoleTool {
			continue
		}
		body, ref, ok := strings.Cut(contentToText(msg.Content), "\n(ref_id: ")
		if !ok || !toolhistory.ValidRef(strings.TrimSuffix(ref, ")")) {
			t.Fatalf("missing archive reference for %s", msg.ToolCallID)
		}
		bodies[msg.ToolCallID] = body
	}
	if bodies["first"] != first.result || bodies["second"] != prefix+"\n...(工具输出过长，已截断)" {
		t.Fatalf("unexpected tool bodies: first=%d bytes, second=%d bytes", len(bodies["first"]), len(bodies["second"]))
	}
}

func TestToolHistoryResultsShareContextLimit(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	// Each punctuation mark costs one estimated token. Either result fits,
	// but retaining both must stop the next request before provider dispatch.
	tool := &staticTool{name: "fixture_read", result: strings.Repeat("!", MaxContextTokens/2)}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	provider := &scriptedLLMProvider{responses: []*core.ChatResponse{
		toolCallResponse("first", tool.Name(), `{"page":1}`),
		toolCallResponse("second", tool.Name(), `{"page":2}`),
	}}
	e.Provider, e.MaxIterations = provider, 3
	result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, mustRun(ctx))
	if result.Error == nil || !strings.Contains(result.Error.Error(), "context tokens") || provider.rounds != 2 {
		t.Fatalf("expected the context limit after two requests, got calls=%d err=%v", provider.rounds, result.Error)
	}
}

type historySlowTool struct {
	staticTool
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (t *historySlowTool) ExecuteResult(context.Context, string) (core.ToolExecutionResult, error) {
	t.calls.Add(1)
	close(t.entered)
	<-t.release
	return core.ToolExecutionResult{Content: "late external result"}, nil
}

func TestToolHistoryInterruptedExecutionRetainsLateOriginal(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tool := &historySlowTool{staticTool: staticTool{name: "fixture-slow"}, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan core.ToolExecutionResult, 1)
	go func() {
		output, _ := e.executeRecordedTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}})
		done <- output
	}()
	select {
	case <-tool.entered:
	case <-done:
		t.Fatal("tool finished without starting its executor")
	case <-time.After(3 * time.Second):
		cancel()
		close(tool.release)
		t.Fatal("tool did not reach its executor")
	}
	// The executor is blocked inside its first call. Its initial record must
	// already be readable and restricted while the execution is in flight.
	records, err := e.ToolHistory.Export(ctx)
	if err != nil || len(records) != 1 || records[0].Tool != tool.Name() || records[0].State != "running" || !records[0].Restricted {
		t.Errorf("started tool without one restricted running record: %+v (err=%v)", records, err)
	}
	cancel()
	output := <-done
	close(tool.release)
	if !toolhistory.ValidRef(output.HistoryRefID) {
		t.Fatal("interrupted execution lost reference")
	}
	scope, _ := ToolHistoryScope(mustRun(ctx))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, err := e.ToolHistory.Read(context.Background(), scope, output.HistoryRefID)
		if err == nil && r.State == "executed" {
			if r.ResultRaw != "late external result" || !r.Restricted || r.ForModel().ResultRaw != "" || tool.calls.Load() != 1 {
				t.Fatalf("late result changed or escaped review: %+v", r)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("late original was not archived")
}

func TestToolHistoryStorageFailureDoesNotExecuteTool(t *testing.T) {
	e, ctx, db := historyEngine(t)
	if _, err := db.SQL.Exec(`DROP TABLE tool_history`); err != nil {
		t.Fatal(err)
	}
	tool := &structuredResultTool{staticTool: staticTool{name: "fixture-tool"}, output: core.ToolExecutionResult{Content: "must not execute"}}
	var calls atomic.Int32
	counted := recordedTool{ToolExecutor: tool, execute: func(context.Context) (core.ToolExecutionResult, error) { calls.Add(1); return tool.output, nil }}
	if _, err := e.executeRecordedTool(ctx, counted, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}); !errors.Is(err, errToolHistoryStorage) {
		t.Fatalf("archive outage ignored: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("external action executed without durable reference")
	}
}

func TestToolHistoryDoesNotExposePrivateErrorDiagnostics(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	for _, test := range []struct {
		raw string
		err error
	}{
		{raw: `{"isError":true,"content":[{"type":"text","text":"fixture-private-diagnostic"}]}`},
		{err: errors.New("fixture-private-diagnostic")},
	} {
		tool := &structuredResultTool{staticTool: staticTool{name: "fixture-tool"}, output: core.ToolExecutionResult{Content: "safe error reference", RawResult: test.raw}, err: test.err}
		output, _ := e.executeRecordedTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{}`}})
		if _, err := e.finishToolHistory(ctx, output, "safe error reference", false); err != nil {
			t.Fatal(err)
		}
		scope, _ := ToolHistoryScope(mustRun(ctx))
		r, err := e.ToolHistory.Read(ctx, scope, output.HistoryRefID)
		if err != nil || !r.Restricted || r.ForModel().MCPResultRaw != "" || r.ForModel().Error != "" || !strings.Contains(r.ForModel().ModelResultRaw, "safe error reference") {
			t.Fatalf("diagnostics escaped original error boundary: %+v %v", r, err)
		}
	}
}

func TestToolHistoryKeepsRepairHintWithPrivateOriginal(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	const raw = "渲染失败: fixture-visible-diagnostic"
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, err: core.NewToolFailure(core.ToolInvalidArguments, "请修正 width", errors.New(raw))}
	output, execErr := e.executeRecordedTool(ctx, tool, ToolCall{Function: ToolCallFunction{Name: tool.Name(), Arguments: `{"format":"markdown","content":"x"}`}})
	if execErr == nil || execErr.Error() != raw {
		t.Fatalf("unexpected execution error: %v", execErr)
	}
	reply := e.reportToolExecutionError(tool.Name(), execErr, "")
	if _, err := e.finishToolHistory(ctx, output, reply, false); err != nil {
		t.Fatal(err)
	}
	scope, _ := ToolHistoryScope(mustRun(ctx))
	r, err := e.ToolHistory.Read(ctx, scope, output.HistoryRefID)
	if err != nil || !r.Restricted || r.Error != raw || r.ForModel().Error != "" || !strings.Contains(r.ForModel().ModelResultRaw, "请修正 width") || strings.Contains(r.ForModel().ModelResultRaw, raw) {
		t.Fatalf("unexpected diagnostics in tool history: %+v %v", r, err)
	}
}

func TestToolHistoryArchivesActualDeliveryAndSecurityOutcome(t *testing.T) {
	for _, name := range []string{"delivered", "delivery failure", "security rejection", "classifier failure"} {
		t.Run(name, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			run := mustRun(ctx)
			sends := 0
			run.SendHook = func(string) error {
				sends++
				if name == "delivery failure" {
					return errors.New("fixture-private-delivery-diagnostic")
				}
				return nil
			}
			tool := &structuredResultTool{staticTool: staticTool{name: "send_message"}, output: core.ToolExecutionResult{
				Content: "fixture-private-original", MessagePayload: `{"messages":[{"type":"plain","text":"fixture-message"}]}`,
			}}
			e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
			e.Provider = &sequentialProvider{responses: []core.ChatResponse{
				{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "fixture-call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}}}},
				{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "fixture-final"}},
			}}
			if name == "security rejection" || name == "classifier failure" {
				e.Security = security.NewController(t.TempDir())
				e.Security.SetMode(security.ControlModeAggressive)
				e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
					if input.Stage == security.StageToolResult {
						if name == "classifier failure" {
							return security.ClassificationResult{}, errors.New("fixture-private-classifier-diagnostic")
						}
						return security.ClassificationResult{Category: security.RiskCategoryDataExfiltration, RiskLevel: security.RiskLevelHigh}, nil
					}
					return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
				}})
			}
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture-input"}}, run)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			records, err := e.ToolHistory.Export(ctx)
			if err != nil || len(records) != 1 {
				t.Fatalf("archive missing: %v %v", records, err)
			}
			r := records[0]
			blocked := name == "security rejection" || name == "classifier failure"
			if r.State != "complete" || r.ResultRaw != tool.output.Content || r.Restricted != (blocked || name == "delivery failure") || (sends == 0) != blocked {
				t.Fatalf("execution/security/delivery state changed: %+v sends=%d", r, sends)
			}
			if blocked && (r.ForModel().ResultRaw != "" || strings.Contains(r.ForModel().ModelResultRaw, "fixture-private")) {
				t.Fatal("historical read bypassed security isolation")
			}
			want := "消息已发送"
			if name == "delivery failure" {
				want = "消息发送失败"
			}
			if !blocked && !strings.Contains(r.ModelResultRaw, want) {
				t.Fatalf("archive confused message preparation and delivery: %+v", r)
			}
		})
	}
}

func TestToolHistoryStickerPairReferencesAndStorageFailures(t *testing.T) {
	for _, stage := range []string{"success", "before execution", "after execution", "after delivery"} {
		t.Run(stage, func(t *testing.T) {
			e, ctx, db := historyEngine(t)
			run := mustRun(ctx)
			calls, sends := 0, 0
			dropHistory := func() {
				if _, err := db.SQL.Exec(`DROP TABLE tool_history`); err != nil {
					t.Error(err)
				}
			}
			tool := recordedTool{ToolExecutor: &staticTool{name: "fixture-pair"}, execute: func(context.Context) (core.ToolExecutionResult, error) {
				calls++
				if stage == "after execution" {
					dropHistory()
				}
				payload := `{"messages":[{"type":"plain","text":"fixture-message"}]}`
				if calls == 2 {
					payload = `{"messages":[{"type":"image","path":"/fixture/sticker.png","is_sticker":true}]}`
				}
				return core.ToolExecutionResult{Content: "fixture-prepared", MessagePayload: payload}, nil
			}}
			textTool, stickerTool := tool, tool
			textTool.ToolExecutor = &staticTool{name: "send_message"}
			stickerTool.ToolExecutor = &staticTool{name: "send_sticker"}
			e.ToolRegistry = map[string]ToolExecutor{"send_message": textTool, "send_sticker": stickerTool}
			run.SendHook = func(string) error {
				sends++
				if stage == "after delivery" {
					dropHistory()
				}
				return nil
			}
			ctx = WithRunContext(ctx, run)
			if stage == "before execution" {
				dropHistory()
			}
			call := func(name string) ToolCall {
				return ToolCall{ID: name + "-fixture", Function: ToolCallFunction{Name: name, Arguments: `{}`}}
			}
			request, _ := e.dialogueTools(ctx, e.requestRegistry())
			text, sticker, err := dialogueServices{engine: e}.deliverStickerPair(request, &run, call("send_message"), call("send_sticker"))
			switch stage {
			case "success":
				if err != nil || calls != 2 || sends != 1 || !toolhistory.ValidRef(text.ToolHistoryRefID) || !toolhistory.ValidRef(sticker.ToolHistoryRefID) || text.ToolHistoryRefID == sticker.ToolHistoryRefID {
					t.Fatalf("pair lost references/delivery: %+v %+v %v calls=%d sends=%d", text, sticker, err, calls, sends)
				}
				records, err := e.ToolHistory.Export(ctx)
				if err != nil || len(records) != 2 {
					t.Fatal("pair archives missing", err)
				}
				for _, r := range records {
					if r.State != "complete" || r.Restricted || !strings.Contains(r.ModelResultRaw, "消息已发送") {
						t.Fatalf("pair archive incomplete: %+v", r)
					}
				}
			case "before execution":
				if !errors.Is(err, errToolHistoryStorage) || calls != 0 || sends != 0 {
					t.Fatalf("pair continued after storage failure: %v calls=%d sends=%d", err, calls, sends)
				}
			case "after execution":
				if !errors.Is(err, errToolHistoryStorage) || calls != 1 || sends != 0 {
					t.Fatalf("pair continued after missing result: %v calls=%d sends=%d", err, calls, sends)
				}
			case "after delivery":
				if !errors.Is(err, errToolHistoryStorage) || calls != 2 || sends != 1 {
					t.Fatalf("pair replayed after delivery: %v calls=%d sends=%d", err, calls, sends)
				}
			}
		})
	}
}

func TestToolHistoryGroupAwarenessArchivesSystemOriginSend(t *testing.T) {
	for _, platform := range []string{"onebot", "fixture-platform"} {
		t.Run(platform, func(t *testing.T) {
			e, service, _, sends := awarenessFixture(t)
			archiveEngine, _, _ := historyEngine(t)
			e.ToolHistory = archiveEngine.ToolHistory
			target := AwarenessTargetFor(platform, "group", "fixture-group")
			args := `{"messages":[{"type":"plain","text":"fixture-awareness-message"}]}`
			tool := &proactiveMessageTool{structuredResultTool: structuredResultTool{staticTool: staticTool{name: "send_message"}, output: core.ToolExecutionResult{Content: args, MessagePayload: args}}}
			e.ToolRegistry = map[string]ToolExecutor{"send_message": tool}
			calls := 0
			e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				run, _ := RunContextFromContext(ctx)
				if run.ActorPlatform != "system" || run.ActorUserID != target.SessionID || !run.Awareness || !run.Proactive {
					t.Fatalf("awareness borrowed member authority: %+v", run)
				}
				calls++
				if calls > 1 {
					last := req.Messages[len(req.Messages)-1]
					if last.Role != core.RoleTool || !strings.Contains(contentToText(last.Content), "fa_toolcall_") {
						t.Error("system-origin tool result lost its history reference")
					}
					return finalInjection(""), nil
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "fixture-awareness-call", Type: "function", Function: core.ToolCallFunction{Name: "send_message", Arguments: args}}}}}, nil
			})
			service.Trigger(e.Context(), target)
			if len(*sends) != 1 {
				t.Fatalf("awareness sends=%d, want 1", len(*sends))
			}
			records, err := e.ToolHistory.Export(context.Background())
			if err != nil || len(records) != 1 {
				t.Fatalf("awareness tool call not archived: count=%d err=%v", len(records), err)
			}
			r := records[0]
			wantScope := (chathistory.Scope{Platform: platform, MessageType: "group", TargetID: target.ID}).Canonical()
			if r.Scope != wantScope || r.ActorID != target.SessionID || r.SourceMessageID != "" || r.ArgumentsRaw != args || r.ResultRaw != args || r.State != "complete" || r.Restricted || !strings.Contains(r.ModelResultRaw, "消息已发送") {
				t.Fatalf("system-origin archive lost scope, identity or result: %+v", r)
			}
			// A regular member in this group can recover the same archived result.
			scope, allowed := ToolHistoryScope(RunContext{ActorPlatform: platform, ActorUserID: "fixture-member", RouteScope: modelrouter.Scope{Platform: platform, GroupID: target.ID}})
			if !allowed {
				t.Fatal("member group scope was rejected")
			}
			if got, err := e.ToolHistory.Read(context.Background(), scope, r.RefID); err != nil || got.ResultRaw != args {
				t.Fatalf("group member cannot recover awareness tool result: %v", err)
			}
		})
	}
}

func TestToolHistorySystemOriginRequiresTrustedAwarenessGroup(t *testing.T) {
	base := RunContext{ActorPlatform: "system", ActorUserID: "group:fixture-group", SessionID: "group:fixture-group",
		RouteScope: modelrouter.Scope{Platform: "qq", GroupID: "fixture-group"}, Awareness: true, Proactive: true}
	for _, test := range []struct {
		name   string
		change func(*RunContext)
	}{
		{"mock", func(r *RunContext) { r.Mock = true }},
		{"not awareness", func(r *RunContext) { r.Awareness = false }},
		{"not proactive", func(r *RunContext) { r.Proactive = false }},
		{"private route", func(r *RunContext) { r.RouteScope.GroupID = "" }},
		{"no platform", func(r *RunContext) { r.RouteScope.Platform = "" }},
		{"system route", func(r *RunContext) { r.RouteScope.Platform = "system" }},
		{"foreign group", func(r *RunContext) { r.RouteScope.GroupID = "fixture-foreign" }},
		{"foreign platform", func(r *RunContext) { r.RouteScope.Platform = "telegram" }},
		{"foreign session", func(r *RunContext) { r.SessionID = "group:fixture-foreign" }},
		{"member actor", func(r *RunContext) { r.ActorUserID = "fixture-member" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := base
			test.change(&run)
			if _, allowed := ToolHistoryScope(run); allowed {
				t.Fatal("invalid system-origin run acquired a conversation archive scope")
			}
		})
	}
}

func TestOversizedToolCauseNeverReachesModelOrWatchdog(t *testing.T) {
	const marker = "PRIVATE-TOOL-CAUSE"
	e, ctx, _ := historyEngine(t)
	raw := strings.Repeat("x", security.MaxInspectionSize) + marker
	tool := &structuredResultTool{staticTool: staticTool{name: "send_rich_image"}, err: core.NewToolFailure(core.ToolInvalidArguments, "请修正 width", errors.New(raw))}
	e.ToolRegistry = map[string]ToolExecutor{tool.Name(): tool}
	inspected := ""
	e.Security = security.NewController(t.TempDir())
	e.Security.SetMode(security.ControlModeAggressive)
	e.Security.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult {
			inspected = input.Content
		}
		return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
	}})
	e.Provider = &sequentialProvider{responses: []core.ChatResponse{
		{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "fixture-call", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}}}},
		{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}},
	}}
	if result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run"}}, mustRun(ctx)); result.Error != nil {
		t.Fatal(result.Error)
	}
	records, err := e.ToolHistory.Export(ctx)
	if err != nil || len(records) != 1 || !strings.HasSuffix(records[0].Error, marker) {
		t.Fatal("archive lost the private cause", err)
	}
	visible := records[0].ForModel()
	if !strings.Contains(inspected, "请修正 width") || strings.Contains(inspected, marker) ||
		!strings.Contains(visible.ModelResultRaw, "请修正 width") || strings.Contains(visible.ModelResultRaw, marker) || visible.Error != "" {
		t.Fatal("private cause escaped the archive, or the repair hint was lost")
	}
}

// Inject faults between independently committed steps, not inside the SQL store.
type interruptedArchive struct {
	toolArchive
	fault  string
	cancel context.CancelFunc
}

func (a interruptedArchive) Save(ctx context.Context, r toolhistory.Record) error {
	if a.fault == r.State {
		return errors.New("archive write failed")
	}
	if err := a.toolArchive.Save(ctx, r); err != nil {
		return err
	}
	if r.State == "running" && a.cancel != nil {
		a.cancel()
	}
	return nil
}

func (a interruptedArchive) Read(ctx context.Context, scope chathistory.Scope, ref string) (toolhistory.Record, error) {
	if a.fault == "read" {
		return toolhistory.Record{}, errors.New("archive read failed")
	}
	return a.toolArchive.Read(ctx, scope, ref)
}

func TestToolRecorderFailureBoundaries(t *testing.T) {
	for _, tc := range []struct {
		fault, retained string
		calls           int
	}{
		{"running", "", 0}, {"cancel", "", 0}, {"executed", "running", 1}, {"read", "executed", 1}, {"complete", "executed", 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			e.Scope = runtimescope.New(nil, nil, nil)
			defer e.Scope.Cancel()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			recorder := e.toolRecorder()
			archive := interruptedArchive{toolArchive: recorder.archive, fault: tc.fault}
			wantErr := errToolHistoryStorage
			if tc.fault == "cancel" {
				archive.cancel = cancel
				wantErr = context.Canceled
			}
			recorder.archive = archive
			var calls atomic.Int32
			tool := recordedTool{execute: func(context.Context) (core.ToolExecutionResult, error) {
				calls.Add(1)
				return core.ToolExecutionResult{Content: "private original"}, nil
			}}
			output, err := recorder.execute(ctx, tool, ToolCall{Function: ToolCallFunction{Name: "fixture", Arguments: `{}`}})
			if err == nil {
				_, err = recorder.finish(ctx, output, "reviewed", false)
			}
			if !errors.Is(err, wantErr) || int(calls.Load()) != tc.calls || (e.Context().Err() != nil) != (tc.fault != "cancel") {
				t.Fatalf("error=%v calls=%d instance error=%v", err, calls.Load(), e.Context().Err())
			}
			rows, err := e.ToolHistory.Export(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if tc.retained == "" {
				if len(rows) != 0 {
					t.Fatalf("unstarted call retained: %+v", rows)
				}
			} else if len(rows) != 1 || rows[0].State != tc.retained || !rows[0].Restricted || rows[0].ForModel().ResultRaw != "" {
				t.Fatalf("lost or exposed earlier commit: %+v", rows)
			}
		})
	}
}
