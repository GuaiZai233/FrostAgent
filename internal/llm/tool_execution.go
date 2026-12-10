package llm

import (
	"context"
	"encoding/json"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

type contextualToolExecutor interface {
	ExecuteContext(ctx context.Context, args string) (string, error)
}

// executeToolResult adapts legacy executors at one compatibility boundary.
// Builtin tools implement StructuredToolExecutor and bypass text inference.
func executeToolResult(ctx context.Context, tool ToolExecutor, call ToolCall) (core.ToolExecutionResult, error) {
	var raw string
	ctx = core.WithRawToolResultReceiver(ctx, func(value string) { raw = value })
	if structured, ok := tool.(core.StructuredToolExecutor); ok {
		result, err := structured.ExecuteResult(ctx, call.Function.Arguments)
		if raw != "" {
			result.RawResult = raw
		}
		return result, err
	}
	var content string
	var err error
	if contextual, ok := tool.(contextualToolExecutor); ok {
		content, err = contextual.ExecuteContext(ctx, call.Function.Arguments)
	} else {
		content, err = tool.Execute(call.Function.Arguments)
	}
	result := core.ToolExecutionResult{Content: content, RawResult: raw}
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

// reportDeliveryError reports a delivery failure under the tool's error
// visibility policy (see IsToolErrorVisible): visible tools get the complete
// diagnostic so the model can act on it, other tools keep the masked
// reference. The second return value reports whether the returned text is a
// fresh diagnostic produced after result inspection, which the caller must
// bound and security-check before releasing it.
func (e *Engine) reportDeliveryError(category logs.Category, summary, toolName string, err error, traceID ...string) (string, bool) {
	if IsToolErrorVisible(toolName) {
		return e.Log().ReportErrorVisible(category, summary, err, traceID...), true
	}
	return e.Log().ReportError(category, summary, err, traceID...), false
}

// deliverToolResult owns pending message delivery and session validity checks.
// Call only after tool-result security inspection permits delivery. The third
// return value reports whether the returned text was produced after that
// inspection: for visible tools both the hook's error diagnostic and the hook's
// own result content qualify, because adapters may report a rejected send as
// structured content with a nil error. The caller must bound such text and run
// the tool-result security check on it before the model or the history record
// can see it.
func (e *Engine) deliverToolResult(ctx context.Context, toolName string, result core.ToolExecutionResult, content string) (string, bool, bool) {
	run, ok := RunContextFromContext(ctx)
	if ok && result.PlatformActionPayload != "" {
		if run.Proactive || run.Mock || run.PlatformActionHook == nil || len(result.PlatformActionPayload) > MaxToolOutputBytes {
			return "QQ 扩展操作不可用，未发送", false, false
		}
		if runCanceled(ctx) {
			return "QQ 操作取消：会话已取消", false, false
		}
		if run.SessionID != "" && run.Epoch > 0 && e.SessionManager != nil {
			if current, exists := e.SessionManager.Get(run.SessionID); exists {
				if s, isSession := current.(*SessionContext); isSession && s.Epoch() != run.Epoch {
					return "QQ 操作取消：会话已重置", false, false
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
			reply, diagnostic := e.reportDeliveryError(logs.WEBSOCKET, "QQ 操作失败", toolName, err, run.SessionID)
			return reply, false, diagnostic
		}
		return delivery.Content, delivery.MessagesSent > delivery.ExternalMessagesSent, IsToolErrorVisible(toolName)
	}
	if !ok || run.SendHook == nil || result.MessagePayload == "" || len(result.MessagePayload) > MaxToolOutputBytes {
		return content, false, false
	}
	if runCanceled(ctx) {
		return "消息发送取消：会话已取消", false, false
	}
	if run.Proactive {
		var filtered bool
		result.MessagePayload, filtered = filterStickerMessages(result.MessagePayload)
		if filtered && result.MessagePayload == "" {
			return "主动回复禁止发送表情包。", false, false
		}
	}
	if run.SessionID != "" && run.Epoch > 0 && e.SessionManager != nil {
		if current, ok := e.SessionManager.Get(run.SessionID); ok {
			if session, ok := current.(*SessionContext); ok && session.Epoch() != run.Epoch {
				return "消息发送取消：会话已重置", false, false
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
		reply, diagnostic := e.reportDeliveryError(logs.WEBSOCKET, "消息发送失败", toolName, err, run.SessionID)
		return reply, false, diagnostic
	}
	return "消息已发送", true, false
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
