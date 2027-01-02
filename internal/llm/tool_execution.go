package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
)

type contextualToolExecutor interface {
	ExecuteContext(ctx context.Context, args string) (string, error)
}

// executeToolResult adapts legacy executors at one compatibility boundary.
// Builtin tools implement StructuredToolExecutor and bypass text inference.
func executeToolResult(ctx context.Context, tool ToolExecutor, call ToolCall) (core.ToolExecutionResult, error) {
	var raw string
	var historyRestricted bool
	var historyModelPrivate bool
	ctx = core.WithRawToolResultReceiver(ctx, func(value string) { raw = value })
	ctx = core.WithToolHistoryRestrictionReceiver(ctx, func() { historyRestricted = true })
	ctx = core.WithToolHistoryModelPrivateReceiver(ctx, func() { historyModelPrivate = true })
	if structured, ok := tool.(core.StructuredToolExecutor); ok {
		result, err := structured.ExecuteResult(ctx, call.Function.Arguments)
		if raw != "" {
			result.RawResult = raw
		}
		result.HistoryRestricted = result.HistoryRestricted || historyRestricted
		result.HistoryModelPrivate = result.HistoryModelPrivate || historyModelPrivate
		result.HistoryRestricted = result.HistoryRestricted || result.HistoryModelPrivate
		return result, err
	}
	var content string
	var err error
	if contextual, ok := tool.(contextualToolExecutor); ok {
		content, err = contextual.ExecuteContext(ctx, call.Function.Arguments)
	} else {
		content, err = tool.Execute(call.Function.Arguments)
	}
	result := core.ToolExecutionResult{Content: content, RawResult: raw, HistoryRestricted: historyRestricted, HistoryModelPrivate: historyModelPrivate}
	result.HistoryRestricted = result.HistoryRestricted || result.HistoryModelPrivate
	if err == nil {
		result.MemoryWritten = isMemoryWriteAction(call, content)
		if looksLikeMessagePayload(content) {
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
func (e *Engine) deliverToolResult(ctx context.Context, toolName string, result core.ToolExecutionResult, content string) (string, bool, toolDeliveryStatus) {
	run, ok := RunContextFromContext(ctx)
	if ok && result.PlatformActionPayload != "" {
		if run.Proactive || run.Mock || run.PlatformActionHook == nil || len(result.PlatformActionPayload) > MaxToolOutputBytes {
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
			var err error
			delivery, err = run.PlatformActionHook(ctx, result.PlatformActionPayload)
			for i := 0; i < delivery.MessagesSent; i++ {
				e.RecordBotMessage(delivery.StickerSent)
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
	if !ok || run.SendHook == nil || result.MessagePayload == "" {
		return content, false, deliveryUnchanged
	}
	if len(result.MessagePayload) > MaxToolOutputBytes {
		if toolName == "send_message" {
			return fmt.Sprintf("消息未发送：序列化后的消息超过 %d KiB 上限，请缩短内容后重试。", MaxToolOutputBytes/1024), false, deliveryFailed
		}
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
		err := run.SendHook(result.MessagePayload)
		if err == nil && !run.Mock {
			e.RecordBotMessage(hasStickerImage(result.MessagePayload))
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
