package llm

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

type optInTool struct{ *toggleTool }

func (optInTool) IsProactiveAllowed() bool { return true }

func TestGoToolAdapterPreservesResults(t *testing.T) {
	var e Engine
	var r toolruntime.Registry
	out := core.ToolExecutionResult{Content: "model", MemoryWritten: true, HistoryRestricted: true, HistoryRefID: "ref", RawResult: "raw", MessagePayload: "pending", PlatformActionPayload: "action"}
	structured := &structuredResultTool{staticTool: staticTool{name: "structured"}, output: out, err: timesleep.ErrTimeout}
	contextual := newToggleTool("contextual")
	contextual.run = func(ctx context.Context) (string, error) {
		if mustRun(ctx).SessionID != "session" {
			t.Fatal("missing run context")
		}
		core.RestrictToolHistory(ctx)
		core.CaptureRawToolResult(ctx, "wire")
		return `{"messages":[{}]}`, nil
	}
	if _, err := e.RegisterBuiltin(&r, contextual, false); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []ToolExecutor{structured, &staticTool{name: "memory", result: "记忆已写入"}, &staticTool{name: "ordinary", result: `{"messages":[{}]}`}} {
		if _, err := e.registerGoTool(&r, tool, false, true); err != nil {
			t.Fatal(err)
		}
	}
	q, _ := e.dialogueTools(WithRunContext(t.Context(), RunContext{SessionID: "session"}), &r)
	for name, want := range map[string]core.ToolExecutionResult{
		"structured": out,
		"contextual": {Content: `{"messages":[{}]}`, RawResult: "wire", HistoryRestricted: true},
		"memory":     {Content: "记忆已写入", MemoryWritten: true},
		"ordinary":   {Content: `{"messages":[{}]}`},
	} {
		i, ok := q.bind(ToolCall{Function: ToolCallFunction{Name: name, Arguments: `{"action":"write"}`}})
		if !ok {
			t.Fatal(name)
		}
		got, err := i.Execute(q.ctx)
		if got != want || (name == "structured" && !errors.Is(err, timesleep.ErrTimeout)) || (name != "structured" && err != nil) {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
}

func TestToolRequestRunPolicies(t *testing.T) {
	var e Engine
	var r toolruntime.Registry
	child := newToggleTool("sandbox_read_file")
	for _, tool := range []ToolExecutor{child, newToggleTool("memory"), newToggleTool("read_tool_history"), optInTool{newToggleTool("send_message")}, optInTool{newToggleTool("send_sticker")}, newToggleTool(SubagentToolName)} {
		if _, err := e.RegisterBuiltin(&r, tool, tool.Name() == child.Name()); err != nil {
			t.Fatal(err)
		}
	}
	for _, awareness := range []bool{false, true} {
		q, tools := e.dialogueTools(WithRunContext(t.Context(), RunContext{Proactive: true, Awareness: awareness}), &r)
		want := proactive.SpecificReplyParameters()
		if awareness {
			want = proactive.AwarenessParameters()
		}
		if len(tools) != 2 || !q.snapshot.Has("memory") || tools[1].Name != "send_message" || !reflect.DeepEqual(tools[1].Parameters, want) {
			t.Fatalf("proactive tools: %v", tools)
		}
	}
	q, _ := e.dialogueTools(WithRunContext(t.Context(), RunContext{TempChat: &TempChat{NoMemory: true}}), &r)
	for _, name := range []string{"memory", "read_tool_history", SubagentToolName, child.Name()} {
		if q.snapshot.Has(name) {
			t.Fatalf("advertised %s", name)
		}
	}
	for _, ready := range []bool{false, true} {
		q, tools := e.childTools(t.Context(), &r, []string{child.Name()}, ready)
		if q.snapshot.Has(child.Name()) != ready || len(tools) > 1 {
			t.Fatalf("child tools: %v", tools)
		}
		if ready {
			call := ToolCall{Function: ToolCallFunction{Name: child.Name()}}
			i, _ := q.bind(call)
			if _, err := i.Execute(WithRunContext(q.ctx, RunContext{ActorUserID: "other"})); err == nil {
				t.Fatal("changed actor accepted")
			}
			i, _ = q.bind(call)
			child.enabled.Store(false)
			if _, err := i.Execute(q.ctx); err == nil || child.runs.Load() != 0 {
				t.Fatal("disabled child tool ran")
			}
		}
	}
}

func TestToolRequestRejectsReplacementAuthority(t *testing.T) {
	var e Engine
	var r toolruntime.Registry
	tool := &structuredResultTool{staticTool: staticTool{name: "send_message"}, output: core.ToolExecutionResult{MessagePayload: "ready"}}
	if _, err := e.registerGoTool(&r, tool, false, true); err != nil {
		t.Fatal(err)
	}
	run := RunContext{SessionID: "shared", AdapterID: "adapter", ObservationScope: "connection", ToolHistoryRunID: "child"}
	run.RouteScope.GroupID = "group"
	q, _ := e.dialogueTools(WithRunContext(t.Context(), run), &r)
	call := ToolCall{Function: ToolCallFunction{Name: tool.Name()}}
	for name, change := range map[string]func(*RunContext){
		"route":        func(r *RunContext) { r.RouteScope.GroupID = "other" },
		"subtask":      func(r *RunContext) { r.ToolHistoryRunID = "other" },
		"adapter":      func(r *RunContext) { r.AdapterID = "other" },
		"observations": func(r *RunContext) { r.ObservationScope = "other" },
		"hook":         func(r *RunContext) { r.SendHook = func(string) error { return nil } },
	} {
		t.Run(name, func(t *testing.T) {
			other := mustRun(q.ctx)
			change(&other)
			ctx := WithRunContext(q.ctx, other)
			i, _ := q.bind(call)
			if _, err := i.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
				t.Fatalf("changed authority executed: %v", err)
			}
			i, _ = q.bind(call)
			if _, err := i.Execute(q.ctx); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(i.AdmitDelivery(ctx), toolruntime.ErrUnavailable) {
				t.Fatal("changed authority committed")
			}
		})
	}
}

func TestInstalledToolsNeverFallBackOrTransferPendingDelivery(t *testing.T) {
	for _, phase := range []string{"advertised", "prepared", "removed"} {
		t.Run(phase, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			if err := e.InstallTools(nil, nil); err != nil {
				t.Fatal(err)
			}
			var handle toolruntime.Handle
			var calls, deliveries atomic.Int32
			name := "send_message"
			replacement := newToggleTool(name)
			e.ToolRegistry[name] = replacement // stale management facade
			replace := func() {
				handle.Dispose()
				if phase != "removed" {
					if _, err := e.RegisterBuiltin(e.toolRegistry, replacement, false); err != nil {
						t.Error(err)
					}
				}
			}
			original := recordedTool{ToolExecutor: newToggleTool(name), execute: func(context.Context) (core.ToolExecutionResult, error) {
				calls.Add(1)
				if phase == "prepared" {
					replace()
				}
				return core.ToolExecutionResult{Content: "ready", MessagePayload: `{"messages":[{"type":"plain","text":"prepared"}]}`}, nil
			}}
			var err error
			handle, err = e.RegisterBuiltin(e.toolRegistry, original, false)
			if err != nil {
				t.Fatal(err)
			}
			var rounds atomic.Int32
			e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if rounds.Add(1) == 1 {
					if len(req.Tools) != 1 || req.Tools[0].Name != name {
						return nil, errors.New("missing original")
					}
					if phase != "prepared" {
						replace()
					}
					return toolCallResponse("request", name, "{}"), nil
				}
				if phase == "removed" && len(req.Tools) != 0 {
					return nil, errors.New("facade restored revoked tool")
				}
				return textResponse("done"), nil
			})
			run := mustRun(ctx)
			run.SendHook = func(string) error { deliveries.Add(1); return nil }
			events := observeDialogue(t, e)
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
			events.check(t, int(calls.Load()), 0, false)
			if result.Error != nil || rounds.Load() != 2 || replacement.runs.Load() != 0 || deliveries.Load() != 0 || (calls.Load() == 1) != (phase == "prepared") {
				t.Fatalf("result=%+v rounds=%d calls=%d replacement=%d deliveries=%d", result, rounds.Load(), calls.Load(), replacement.runs.Load(), deliveries.Load())
			}
			records, err := e.ToolHistory.Export(ctx)
			if err != nil || len(records) != 1 || !records[0].Restricted || records[0].State != "complete" {
				t.Fatalf("archive: %+v, %v", records, err)
			}
		})
	}
}

func TestInstallToolsRejectsDuplicateAcrossScopes(t *testing.T) {
	var e Engine
	tool := newToggleTool("read")
	if err := e.InstallTools([]ToolExecutor{tool}, []ToolExecutor{tool}); !errors.Is(err, toolruntime.ErrConflict) || e.toolRegistry != nil || len(e.ToolRegistry) != 0 {
		t.Fatalf("partial install: %v", err)
	}
}
