package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/google/uuid"
)

var errToolHistoryStorage = errors.New("工具历史存储失败，已停止执行；请检查操作状态，勿自动重复执行")

// ToolHistoryScope derives archive authority exclusively from trusted adapter state.
func ToolHistoryScope(run RunContext) (chathistory.Scope, bool) {
	if run.Mock || run.ActorPlatform == "" || run.ActorUserID == "" {
		return chathistory.Scope{}, false
	}
	scope := chathistory.Scope{Platform: run.ActorPlatform, MessageType: "private", TargetID: run.ActorUserID}.Canonical()
	if scope.Platform == "system" {
		// Timer-triggered group work has its own system identity. Only the trusted
		// awareness route may supply its conversation scope, never a member actor.
		scope = (chathistory.Scope{Platform: run.RouteScope.Platform, MessageType: "group", TargetID: run.RouteScope.GroupID}).Canonical()
		if !run.Awareness || !run.Proactive || strings.TrimSpace(run.RouteScope.Platform) == "" || scope.Platform == "system" || scope.Validate() != nil ||
			run.ActorUserID != run.SessionID || run.SessionID != AwarenessTargetFor(scope.Platform, "group", scope.TargetID).SessionID {
			return chathistory.Scope{}, false
		}
		return scope, true
	}
	if run.RouteScope.GroupID != "" {
		if (chathistory.Scope{Platform: run.RouteScope.Platform}).Canonical().Platform != scope.Platform {
			return chathistory.Scope{}, false
		}
		scope.MessageType, scope.TargetID = "group", run.RouteScope.GroupID
	}
	return scope, scope.Validate() == nil
}

type recordedTool struct {
	ToolExecutor
	execute func(context.Context) (core.ToolExecutionResult, error)
}

func (t recordedTool) ExecuteResult(ctx context.Context, _ string) (core.ToolExecutionResult, error) {
	return t.execute(ctx)
}

// toolArchive is the host's instance-bound execution journal. Each write is
// independently durable: no transaction spans tool execution or platform I/O.
// Inspection, export, SQL and any future plugin storage are outside this port.
type toolArchive interface {
	Save(context.Context, toolhistory.Record) error
	Read(context.Context, chathistory.Scope, string) (toolhistory.Record, error)
	DiscardUnstarted(context.Context, chathistory.Scope, string) error
}

type toolRecorder struct {
	archive toolArchive
	pause   func(error)
	run     func(context.Context, ToolExecutor, ToolCall) (core.ToolExecutionResult, error)
}

// Keep the concrete Store on the compatibility facade for management readers.
// Never turn an absent store into a non-nil interface or keep a second binding.
func (e *Engine) toolRecorder() toolRecorder {
	recorder := toolRecorder{pause: e.PauseOnStorageError, run: e.executeInterruptibleTool}
	if e.ToolHistory != nil {
		recorder.archive = e.ToolHistory
	}
	return recorder
}

func (r toolRecorder) save(ctx context.Context, record toolhistory.Record) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := r.archive.Save(writeCtx, record); err != nil {
		r.pause(fmt.Errorf("工具历史写入失败: %w", err))
		return errToolHistoryStorage
	}
	return nil
}

// executeRecordedTool runs a tool and archives the call. ready, when given,
// is checked right before the tool starts (after the initial archive write);
// its error aborts the call as not started.
func (e *Engine) executeRecordedTool(ctx context.Context, tool ToolExecutor, call ToolCall, ready ...func() error) (core.ToolExecutionResult, error) {
	return e.toolRecorder().execute(ctx, tool, call, ready...)
}

func (r toolRecorder) execute(ctx context.Context, tool ToolExecutor, call ToolCall, ready ...func() error) (core.ToolExecutionResult, error) {
	checkReady := func() error {
		for _, check := range ready {
			if err := check(); err != nil {
				return err
			}
		}
		return nil
	}
	run, _ := RunContextFromContext(ctx)
	scope, allowed := ToolHistoryScope(run)
	// A temporary conversation may read the archive but never adds to it.
	if r.archive == nil || !allowed || run.TempChat != nil {
		if err := checkReady(); err != nil {
			return core.ToolExecutionResult{}, err
		}
		return r.run(ctx, tool, call)
	}
	runID := run.ToolHistoryRunID
	if runID == "" {
		runID = uuid.NewString()
	}
	record := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: runID,
		SourceMessageID: run.MemorySource.MessageID, ActorID: run.ActorUserID, Tool: call.Function.Name,
		ArgumentsRaw: call.Function.Arguments, OccurredAt: time.Now().UTC(), State: "running", Restricted: true}
	if err := r.save(ctx, record); err != nil {
		return core.ToolExecutionResult{}, err
	}
	var claimed atomic.Bool
	wrapped := recordedTool{ToolExecutor: tool, execute: func(execCtx context.Context) (core.ToolExecutionResult, error) {
		// Checked before claiming, so a refused call leaves an unstarted
		// record that is discarded below.
		if err := checkReady(); err != nil {
			return core.ToolExecutionResult{}, err
		}
		if runCanceled(execCtx) || !claimed.CompareAndSwap(false, true) {
			return core.ToolExecutionResult{}, context.Canceled
		}
		output, execErr := executeToolResult(execCtx, tool, call)
		var envelope struct {
			IsError bool `json:"isError"`
		}
		_ = json.Unmarshal([]byte(output.RawResult), &envelope)
		output.HistoryRestricted = output.HistoryRestricted || envelope.IsError
		output.HistoryRestricted = output.HistoryRestricted || execErr != nil
		record.ResultRaw, record.MCPResultRaw = output.Content, output.RawResult
		// The bridge stages a host-resolved image separately from JS data.
		// Journal that selection just like the native tool, without turning
		// private delivery data into the model-facing executor response.
		if call.Function.Name == "send_sticker" && output.MessagePayload != "" && output.Content == "" && execErr == nil {
			record.ResultRaw = output.MessagePayload
		}
		record.State, record.CompletedAt = "executed", time.Now().UTC()
		if execErr != nil {
			record.Error = execErr.Error()
		}
		if err := r.save(execCtx, record); err != nil {
			return output, err
		}
		return output, execErr
	}}
	output, err := r.run(ctx, wrapped, call)
	// Cancellation can win while the initial write is in flight or before the
	// worker starts. Claim the pending record before discarding it so a late
	// worker cannot execute without its archive. Started tools own their record.
	if claimed.CompareAndSwap(false, true) {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if discardErr := r.archive.DiscardUnstarted(writeCtx, scope, record.RefID); discardErr != nil {
			r.pause(fmt.Errorf("未启动的工具历史清理失败: %w", discardErr))
			return output, errToolHistoryStorage
		}
		return output, err
	}
	output.HistoryRefID = record.RefID
	return output, err
}

// finishToolHistory captures the actual model result after inspection and delivery.
func (e *Engine) finishToolHistory(ctx context.Context, output core.ToolExecutionResult, content string, restricted bool) (string, error) {
	return e.toolRecorder().finish(ctx, output, content, restricted)
}

func (r toolRecorder) finish(ctx context.Context, output core.ToolExecutionResult, content string, restricted bool) (string, error) {
	if output.HistoryRefID == "" || r.archive == nil {
		return content, nil
	}
	run, _ := RunContextFromContext(ctx)
	scope, allowed := ToolHistoryScope(run)
	if !allowed {
		return content, nil
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	record, err := r.archive.Read(readCtx, scope, output.HistoryRefID)
	if err != nil {
		r.pause(err)
		return "", errToolHistoryStorage
	}
	content += "\n(ref_id: " + record.RefID + ")"
	record.ModelResultRaw, record.Restricted, record.State = content, restricted || output.HistoryRestricted, "complete"
	if err := r.save(ctx, record); err != nil {
		return "", err
	}
	return content, nil
}

// Keep native call/result pairs intact while bounding their archived bodies.
func compactArchivedToolMessages(messages []ChatMessage) {
	remaining := MaxToolOutputBytes
	newest := true
	for i := len(messages) - 1; i >= 0; i-- {
		msg := &messages[i]
		if msg.Role != "tool" || !toolhistory.ValidRef(msg.ToolHistoryRefID) {
			continue
		}
		body := contentToText(msg.Content)
		if newest {
			newest = false
			remaining = max(0, remaining-len(body))
			continue
		}
		if len(body) <= remaining {
			remaining -= len(body)
			continue
		}
		msg.Content = "【历史工具结果已归档，请用 read_tool_history 读取原文】 (ref_id: " + msg.ToolHistoryRefID + ")"
	}
}
