package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// InstallObservations is a construction-time binding like InstallTools. A
// standalone Engine retains the zero publisher (no background work).
func (e *Engine) InstallObservations(p observation.Publisher) { e.observations = p }

// dialogueServices is local to a single foreground run. Neither synchronous
// operation accepts an event as authorization. Both use the request's private
// P1 invocation, including both registrations for a paired delivery.
type dialogueServices struct {
	engine *Engine
	events observation.Run
}

func (s dialogueServices) invoke(ctx context.Context, invocation *toolruntime.Invocation, call ToolCall) (core.ToolExecutionResult, error) {
	return s.engine.executeRecordedTool(ctx, recordedTool{execute: func(worker context.Context) (core.ToolExecutionResult, error) {
		result, err := invocation.ExecuteGuarded(worker, s.events, func() error {
			if err := s.checkToolAccess(worker); err != nil {
				return err
			}
			if run, ok := RunContextFromContext(worker); ok && run.dialogue != nil && !s.engine.ToolEnabled(call.Function.Name) {
				return toolruntime.ErrUnavailable
			}
			return nil
		})
		if payload := invocation.StagedMessage(); err == nil && payload != "" {
			result.MessagePayload = payload
		}
		return result, err
	}}, call, func() error { return s.checkToolAccess(ctx) })
}

// Archive and transport waits can outlive a successful review. Check the
// original authority again before starting work or admitting a send.
func (s dialogueServices) checkToolAccess(ctx context.Context) error {
	run, ok := RunContextFromContext(ctx)
	if !ok {
		return ctx.Err()
	}
	if err := s.engine.securityAccessContext(ctx, run); err != nil {
		return err
	}
	if runCanceled(ctx) || s.engine.subagentEpochStale(run) {
		return context.Canceled
	}
	if run.modelRetired() {
		return pluginlife.ErrRetired
	}
	return nil
}

type contextualToolExecutor interface {
	ExecuteContext(ctx context.Context, args string) (string, error)
}

// executeToolResult adapts legacy executors at one compatibility boundary.
// Builtin tools implement StructuredToolExecutor and bypass text inference.
func executeToolResult(ctx context.Context, tool ToolExecutor, call ToolCall) (core.ToolExecutionResult, error) {
	return executeGoTool(ctx, tool, call, false)
}

func executeGoTool(ctx context.Context, tool ToolExecutor, call ToolCall, legacyEffects bool) (core.ToolExecutionResult, error) {
	var raw string
	var historyRestricted bool
	ctx = core.WithRawToolResultReceiver(ctx, func(value string) { raw = value })
	ctx = core.WithToolHistoryRestrictionReceiver(ctx, func() { historyRestricted = true })
	if structured, ok := tool.(core.StructuredToolExecutor); ok {
		result, err := structured.ExecuteResult(ctx, call.Function.Arguments)
		if raw != "" {
			result.RawResult = raw
		}
		result.HistoryRestricted = result.HistoryRestricted || historyRestricted
		return result, err
	}
	var content string
	var err error
	if contextual, ok := tool.(contextualToolExecutor); ok {
		content, err = contextual.ExecuteContext(ctx, call.Function.Arguments)
	} else {
		content, err = tool.Execute(call.Function.Arguments)
	}
	result := core.ToolExecutionResult{Content: content, RawResult: raw, HistoryRestricted: historyRestricted}
	if err == nil && legacyEffects {
		result.MemoryWritten = isMemoryWriteAction(call, content)
		if (call.Function.Name == "send_message" || call.Function.Name == "send_sticker") && looksLikeMessagePayload(content) {
			result.MessagePayload = content
		}
	}
	return result, err
}

// Legacy memory executors retain their existing contract while migrating to
// StructuredToolExecutor. This is never used for the builtin memory tool.
func isMemoryWriteAction(call ToolCall, content string) bool {
	return isMemoryWriteRequest(call) && content == "记忆已写入"
}

func isMemoryWriteRequest(call ToolCall) bool {
	if call.Function.Name != "memory" {
		return false
	}
	var params struct {
		Action string `json:"action"`
	}
	return json.Unmarshal([]byte(call.Function.Arguments), &params) == nil && params.Action == "write"
}

func looksLikeMessagePayload(content string) bool {
	var probe struct {
		Messages []json.RawMessage `json:"messages"`
	}
	return json.Unmarshal([]byte(content), &probe) == nil && len(probe.Messages) > 0
}

func (e *Engine) reportToolExecutionError(name string, err error, sessionID string) string {
	summary := "工具执行失败"
	switch {
	case err == toolruntime.ErrUnavailable:
		return e.reportMissingTool(name, sessionID)
	case errors.Is(err, timesleep.ErrTimeout):
		summary = "Timeout"
		err = core.NewToolFailure(core.ToolTimeout, "等待已结束，请根据刷新后的对话继续", err)
	case errors.Is(err, actionscat.ErrDisabled):
		summary = "工具调用失败：ActionsCat 已被管理员禁用"
		err = core.NewToolFailure(core.ToolUnavailable, "请改用其他可用工具", err)
	}
	return e.Log().ReportToolError(logs.TOOL, summary, fmt.Errorf("tool=%s: %w", name, err), sessionID)
}

func (e *Engine) reportMissingTool(name, sessionID string) string {
	err := core.NewToolFailure(core.ToolUnavailable, "请从当前提供的工具中选择", fmt.Errorf("tool=%s", name))
	return e.Log().ReportToolError(logs.TOOL, "工具调用失败：工具未找到", err, sessionID)
}

type toolDeliveryStatus int

const (
	deliveryUnchanged toolDeliveryStatus = iota
	deliveryInspect
	deliveryFailed
)

// deliverToolResult owns pending message delivery and session validity checks.
// Call only after tool-result security inspection permits delivery. The third
// return value describes fresh adapter text and whether delivery failed, in
// which case the prepared payload must stay private in tool history.
func (s dialogueServices) deliverToolResult(ctx context.Context, toolName string, result core.ToolExecutionResult, content string, pending ...*toolruntime.Invocation) (string, bool, toolDeliveryStatus) {
	e := s.engine
	admit := func() error {
		if err := s.checkToolAccess(ctx); err != nil {
			return err
		}
		if len(pending) == 0 && e.toolRegistry != nil {
			return toolruntime.ErrUnavailable
		}
		if len(pending) > 0 {
			if err := pending[0].AdmitDelivery(ctx, pending[1:]...); err != nil {
				return err
			}
			if err := s.checkToolAccess(ctx); err != nil {
				return err
			}
			return pending[0].CheckCurrent(ctx, pending[1:]...)
		}
		return nil
	}
	run, ok := RunContextFromContext(ctx)
	if ok && result.PlatformActionPayload != "" {
		if run.Proactive || run.Mock || run.PlatformActionHook == nil || len(result.PlatformActionPayload) > maxDeliveryPayloadBytes {
			return "QQ 扩展操作不可用，未发送", false, deliveryUnchanged
		}
		if runCanceled(ctx) {
			return "QQ 操作取消：会话已取消", false, deliveryUnchanged
		}
		if run.SessionID != "" && run.Epoch > 0 && e.SessionManager != nil {
			if current, exists := e.SessionManager.Get(run.SessionID); exists {
				if s, isSession := current.(*SessionContext); isSession && s.Epoch() != run.Epoch {
					return "QQ 操作取消：会话已重置", false, deliveryUnchanged
				}
			}
		}
		var delivery core.PlatformActionResult
		err := awaitDelivery(ctx, func() error {
			if err := admit(); err != nil {
				return err
			}
			var err error
			delivery, err = run.PlatformActionHook(ctx, result.PlatformActionPayload)
			// The adapter counts confirmed actions, including a delivered prefix
			// when a later part failed. A recall or rejected send contributes zero.
			for i := 0; i < delivery.MessagesSent; i++ {
				e.RecordBotMessage(delivery.StickerSent)
				s.events.Sent()
			}
			return err
		})
		if err != nil {
			return e.Log().ReportToolError(logs.WEBSOCKET, "QQ 操作失败", err, run.SessionID), false, deliveryFailed
		}
		status := deliveryUnchanged
		if delivery.Failed {
			status = deliveryFailed
		} else if toolName == "send_rich_image" {
			status = deliveryInspect
		}
		return delivery.Content, delivery.MessagesSent > delivery.ExternalMessagesSent, status
	}
	// A native sender may also be retired while waiting for the adapter's
	// write lock. Legacy callers without a checked hook keep their old path;
	// a staged plugin message never falls back to that path.
	checked := len(pending) != 0 && pending[len(pending)-1].IsStickerSender() &&
		(pending[len(pending)-1].StagedMessage() != "" || (run.CheckedSendHook != nil && !run.Mock && result.MessagePayload != ""))
	if checked && (!ok || run.CheckedSendHook == nil || run.Proactive || run.Mock || result.MessagePayload == "" || len(result.MessagePayload) > maxDeliveryPayloadBytes) {
		return "消息发送取消：受控交付不可用", false, deliveryFailed
	}
	if !ok || (!checked && run.SendHook == nil) || result.MessagePayload == "" || len(result.MessagePayload) > maxDeliveryPayloadBytes {
		return content, false, deliveryUnchanged
	}
	if runCanceled(ctx) {
		return "消息发送取消：会话已取消", false, deliveryUnchanged
	}
	if run.Proactive {
		var filtered bool
		result.MessagePayload, filtered = filterStickerMessages(result.MessagePayload)
		if filtered && result.MessagePayload == "" {
			return "主动回复禁止发送表情包。", false, deliveryUnchanged
		}
	}
	if run.SessionID != "" && run.Epoch > 0 && e.SessionManager != nil {
		if current, ok := e.SessionManager.Get(run.SessionID); ok {
			if session, ok := current.(*SessionContext); ok && session.Epoch() != run.Epoch {
				return "消息发送取消：会话已重置", false, deliveryUnchanged
			}
		}
	}
	if err := awaitDelivery(ctx, func() error {
		var err error
		if checked {
			if err := s.checkToolAccess(ctx); err != nil {
				return err
			}
			recheck, denied := pending[0].AdmitStickerDelivery(ctx, pending[1:]...)
			if denied != nil {
				return denied
			}
			if err := s.checkToolAccess(ctx); err != nil {
				return err
			}
			if err := pending[0].CheckCurrent(ctx, pending[1:]...); err != nil {
				return err
			}
			err = run.CheckedSendHook(result.MessagePayload, func() error {
				// The adapter may hold its write lock here. No SQL or file I/O.
				if runCanceled(ctx) || run.modelRetired() {
					return context.Canceled
				}
				if err := recheck(); err != nil {
					return err
				}
				if runCanceled(ctx) || run.modelRetired() {
					return context.Canceled
				}
				return nil
			})
		} else {
			if err := admit(); err != nil {
				return err
			}
			err = run.SendHook(result.MessagePayload)
		}
		if err == nil && !run.Mock {
			e.RecordBotMessage(hasStickerImage(result.MessagePayload))
			s.events.Sent()
		}
		return err
	}); err != nil {
		return e.Log().ReportToolError(logs.WEBSOCKET, "消息发送失败", err, run.SessionID), false, deliveryFailed
	}
	return "消息已发送", true, deliveryUnchanged
}

func platformActionMessagePayload(raw string) string {
	var action struct {
		Action    string          `json:"action"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal([]byte(raw), &action) == nil && (action.Action == "send" || action.Action == "forward_bundle" || action.Action == "forward_message") {
		return string(action.Arguments)
	}
	return ""
}
