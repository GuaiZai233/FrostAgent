package llm

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Each dispatcher is bound to the exact P1 snapshot used to build one model
// request. No post-response lookup in the live registry can replace it.
type dialogueDispatcher struct {
	run     *dialogueRun
	request toolRequest
}

func (d dialogueDispatcher) Preflight(calls []core.ToolCall, specificReplyDelivered bool) bool {
	r, request := d.run, d.request
	clear(r.startedTools)
	e, toolCtx := r.engine, request.ctx
	// Check the entire batch before any executor can persist data or send
	// messages. A later forbidden call must not leave an earlier partial send.
	if r.hasRunCtx && r.runCtx.Proactive {
		specificReplyCalls := 0
		for _, tc := range calls {
			if tc.Function.Name == "send_message" {
				specificReplyCalls++
			}
			if !request.snapshot.Available(toolCtx, tc.Function.Name) ||
				(tc.Function.Name == "send_message" && (specificReplyDelivered || specificReplyCalls > 1 || !proactiveSendAllowed(r.runCtx, tc.Function.Arguments))) {
				e.Log().WarnWithConsoleSummary(logs.SYSTEM, fmt.Sprintf("主动回复批次包含禁止的工具调用 [%s]，整批静默终止", tc.Function.Name), "主动回复禁止副作用工具")
				return false
			}
		}
	}
	return true
}

func (d dialogueDispatcher) Dispatch(ctx context.Context, pending []core.ToolCall) agent.ToolResult {
	r, request := d.run, d.request
	e, toolCtx := r.engine, request.ctx
	tc := dialogueToolCall(pending[0])
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{Control: agent.Control{Decision: agent.Cancel, Reason: "canceled", Error: err}}
	}
	if r.epochChanged() {
		return agent.ToolResult{Control: agent.Control{Decision: agent.Cancel, Reason: "epoch_changed", Error: errors.New("session epoch invalidated")}}
	}
	if r.pairRequested(pending) {
		if r.policy.provider == nil {
			return agent.ToolResult{Replies: []agent.ToolReply{{Content: "配对发送取消：工具不可用。"}, {Content: "配对发送取消：工具不可用。"}}}
		}
		stickerCall := dialogueToolCall(pending[1])
		r.startedTools[tc.ID], r.startedTools[stickerCall.ID] = true, true
		textResult, stickerResult, archiveErr := r.deliverStickerPair(request, &r.runCtx, tc, stickerCall)
		if archiveErr != nil {
			return agent.ToolResult{Control: agent.Control{Decision: agent.Failure, Error: archiveErr}}
		}
		if runCanceled(ctx) {
			return agent.ToolResult{Control: agent.Canceled()}
		}
		r.markPolicyPreview(1, stickerCall.Function.Name, contentToText(stickerResult.Content))
		return agent.ToolResult{Replies: []agent.ToolReply{
			{Content: contentToText(textResult.Content), HistoryRefID: textResult.ToolHistoryRefID},
			{Content: contentToText(stickerResult.Content), HistoryRefID: stickerResult.ToolHistoryRefID},
		}}
	}
	if gate, ok := e.securityGate(r.runCtx); ok {
		review := gate.ReviewArguments(reviewContext(ctx), tc.Function.Name, tc.Function.Arguments)
		if runCanceled(ctx) || r.epochChanged() {
			return agent.ToolResult{Control: agent.Canceled()}
		}
		if review.Rejected {
			return agent.ToolResult{Replies: []agent.ToolReply{{Content: review.Replacement}}}
		}
		if r.hasRunCtx {
			mergeSecurityNotice(&r.runCtx, review.Warning)
		}
	}
	if r.runCtx.modelRetired() {
		return agent.ToolResult{Control: agent.Control{Decision: agent.Cancel, Reason: "model_retired", Error: pluginlife.ErrRetired}}
	}
	toolCallLog := formatToolCallLog(tc.Function.Name, tc.Function.Arguments)
	e.Log().InfoWithConsoleSummary(logs.TOOL, toolCallLog, "【智能体调用工具】"+tc.Function.Name, r.runCtx.SessionID)

	var out agent.ToolResult
	var toolResult string
	var execution core.ToolExecutionResult
	toolSucceeded := false
	invocation, exists := request.bind(tc)
	if exists {
		var err error
		r.startedTools[tc.ID] = true
		execution, err = r.invoke(withCurrentSecurityNotice(toolCtx, tc.Function.Name, r.runCtx), invocation, tc)
		if errors.Is(err, errToolHistoryStorage) {
			return agent.ToolResult{Control: agent.Control{Decision: agent.Failure, Error: err}}
		}
		if runCanceled(ctx) {
			return agent.ToolResult{MemoryWritten: isMemoryWriteRequest(tc), Control: agent.Control{Decision: agent.Cancel, Reason: "canceled", Error: ctx.Err()}}
		}
		if tc.Function.Name == timesleep.ToolName && (err == nil || errors.Is(err, timesleep.ErrTimeout)) {
			r.refreshPromptPending = true
		}
		if err != nil {
			if errors.Is(err, security.ErrBanUserSuccess) {
				if _, archiveErr := e.finishToolHistory(ctx, execution, err.Error(), false); archiveErr != nil {
					return agent.ToolResult{Control: archiveFailure(archiveErr)}
				}
				if r.hasRunCtx && r.runCtx.Proactive {
					return agent.ToolResult{Control: agent.Control{Decision: agent.Silent}}
				}
				e.Log().WarnWithConsoleSummary(logs.SYSTEM, "Bot 自主封禁用户成功，终止思考循环", "Bot 封禁用户")
				return agent.ToolResult{Control: agent.Control{Decision: agent.Ban, Content: e.Log().ReportError(logs.SYSTEM, security.RejectGatewayMsg, err, r.runCtx.SessionID)}}
			}
			toolResult = e.reportToolExecutionError(tc.Function.Name, err, r.runCtx.SessionID)
		} else {
			toolSucceeded = true
			toolResult = execution.Content
			if IsStaySilentTool(tc.Function.Name) {
				if decision := r.decide(PolicyEvent{Event: "silence"}); decision.Block != "" {
					toolResult = decision.Block
					r.policyReplies[0] = r.policy.provider.identity
				} else {
					e.Log().InfoWithConsoleSummary(logs.SYSTEM, "【智能体选择保持沉默】", "【智能体选择保持沉默】")
					if _, archiveErr := e.finishToolHistory(ctx, execution, toolResult, false); archiveErr != nil {
						return agent.ToolResult{Control: archiveFailure(archiveErr)}
					}
					return agent.ToolResult{Control: agent.Control{Decision: agent.Silent, Reason: StaySilentToolName}}
				}
			}
			if execution.MemoryWritten {
				out.MemoryWritten = true
			}
		}
	} else if reason := request.snapshot.Rejection(tc.Function.Name); reason != nil {
		toolResult = e.reportToolExecutionError(tc.Function.Name, reason, r.runCtx.SessionID)
	} else {
		toolResult = e.reportMissingTool(tc.Function.Name, r.runCtx.SessionID)
	}
	return d.commit(ctx, tc, execution, toolResult, toolSucceeded, invocation, out)
}

func archiveFailure(err error) agent.Control {
	return agent.Control{Decision: agent.Failure, Error: err, OmitUsage: true}
}

// commit inspects both data and pending payloads, consumes the original
// invocation at delivery, and archives only the reviewed model-facing result.
func (d dialogueDispatcher) commit(ctx context.Context, tc ToolCall, execution core.ToolExecutionResult, toolResult string, toolSucceeded bool, invocation *toolruntime.Invocation, out agent.ToolResult) agent.ToolResult {
	r := d.run
	e, toolCtx := r.engine, d.request.ctx
	// 单条工具结果过大保护
	if len(toolResult) > MaxToolOutputBytes {
		largeOutputLog := fmt.Sprintf("工具 [%s] 输出过大 (%d 字节)，已截断至 %d 字节", tc.Function.Name, len(toolResult), MaxToolOutputBytes)
		e.Log().WarnWithConsoleSummary(logs.TOOL, largeOutputLog, "工具输出过大，已截断")
		cut := MaxToolOutputBytes
		for cut > 0 && !utf8.RuneStart(toolResult[cut]) {
			cut--
		}
		toolResult = toolResult[:cut] + "\n...(工具输出过长，已截断)"
	}

	historyRestricted := false
	securityContent := toolResult
	if execution.MessagePayload != "" && execution.MessagePayload != toolResult && len(execution.MessagePayload) <= maxDeliveryPayloadBytes {
		securityContent += "\n" + execution.MessagePayload
	}
	if execution.PlatformActionPayload != "" && execution.PlatformActionPayload != toolResult && len(execution.PlatformActionPayload) <= maxDeliveryPayloadBytes {
		securityContent += "\n" + execution.PlatformActionPayload
	}
	if review := r.reviewToolResult(ctx, tc.Function.Name, securityContent); review.Rejected {
		historyRestricted = true
		toolResult = review.Replacement
		toolSucceeded = false
	}
	if r.runCtx.modelRetired() || runCanceled(ctx) || r.epochChanged() {
		out.Control = agent.Canceled()
		return finishDialogueTool(ctx, e, execution, "", true, out)
	}
	toolResultLog := formatToolResultLog(tc.Function.Name, toolResult)
	e.Log().InfoWithConsoleSummary(logs.TOOL, toolResultLog, "【工具执行结果】...")

	if toolSucceeded {
		payload := execution.MessagePayload
		if execution.PlatformActionPayload != "" {
			payload = platformActionMessagePayload(execution.PlatformActionPayload)
		}
		if payload != "" {
			if d := r.decide(PolicyEvent{Event: "delivery", Sticker: hasStickerImage(payload)}); d.Block != "" {
				r.policyReplies[0] = r.policy.provider.identity
				return finishDialogueTool(ctx, e, execution, d.Block, historyRestricted, out)
			}
		}
		var delivered bool
		var deliveryStatus toolDeliveryStatus
		toolResult, delivered, deliveryStatus = r.deliverToolResult(toolCtx, tc.Function.Name, execution, toolResult, invocation)
		if delivered && r.hasRunCtx && r.runCtx.Proactive && tc.Function.Name == "send_message" {
			out.ReplyDelivered = true
			r.specificReplyEchoes.Record(execution.MessagePayload)
		}
		if deliveryStatus != deliveryUnchanged {
			historyRestricted = historyRestricted || deliveryStatus == deliveryFailed
			// 投递返回的文本（错误诊断，或适配器以 nil error 返回的结构化结果）
			// 产生于结果审查之后：先收敛到模型可见窗口，再过一遍结果安全审查，
			// 通过后才允许进入模型上下文与历史记录；被拦下时记录保持受限。
			toolResult = truncateUTF8(toolResult, MaxToolOutputBytes, "\n...(工具输出过长，已截断)")
			if review := r.reviewToolResult(ctx, tc.Function.Name, toolResult); review.Rejected {
				historyRestricted = true
				toolResult = review.Replacement
			}
		}
	}

	if runCanceled(ctx) {
		out.Control = agent.Canceled()
		return out
	}
	r.markPolicyPreview(0, tc.Function.Name, toolResult)
	return finishDialogueTool(ctx, e, execution, toolResult, historyRestricted, out)
}

func finishDialogueTool(ctx context.Context, e *Engine, execution core.ToolExecutionResult, text string, restricted bool, out agent.ToolResult) agent.ToolResult {
	text, err := e.finishToolHistory(ctx, execution, text, restricted)
	if err != nil {
		out.Control = archiveFailure(err)
		return out
	}
	out.Replies = []agent.ToolReply{{Content: text, HistoryRefID: execution.HistoryRefID}}
	return out
}
