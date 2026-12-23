package llm

import (
	"context"
	"errors"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
)

// dialogueRun holds only the host state for this call. No request, transcript,
// delivery credit or mutable policy state is installed on the shared Engine.
type dialogueRun struct {
	dialogueServices
	runCtx                            RunContext
	hasRunCtx                         bool
	billingActive                     bool
	modelName                         string
	messages                          []ChatMessage
	startedTools                      map[string]bool
	specificReplyEchoes               proactive.ReplyEchoGuard
	refreshPromptPending              bool
	forcedSleepGuidance, toolActivity string
	policy                            policyTurn
	requestedPair                     *policyProvider
	policyReplies                     [2]*byte // ordered annotations for a single or paired dispatch
	batchCurrentAttachments           []core.ContentPart
	batchApplied                      bool
}

func (e *Engine) runLoopWithResult(ctx context.Context, messages []ChatMessage) (result AgentRunResult) {
	runCtx, hasRunCtx := RunContextFromContext(ctx)
	r := &dialogueRun{dialogueServices: dialogueServices{engine: e, events: e.observations.StartRun()},
		runCtx: runCtx, hasRunCtx: hasRunCtx, messages: messages,
		billingActive: e.billingEnabledFor(runCtx, hasRunCtx), startedTools: make(map[string]bool)}
	if hasRunCtx && runCtx.Turn != nil && !runCtx.Proactive && !runCtx.Turn.completion && len(messages) > 0 {
		if last := messages[len(messages)-1]; last.Role == "user" {
			runCtx.Turn.session.recordDialogueBatchInput(runCtx.Turn, last.Content, runCtx.Turn.durable, runCtx.SecurityNotice, runCtx.DialogueAttachments, runCtx.DialogueReplyContext, runCtx.DialogueReplyContextKnown)
			r.runCtx = runCtx
		}
	}
	memoryWritten := runCtx.Turn.memoryState(false)
	defer r.finalize(ctx, &result, memoryWritten)
	modelName := e.ModelName
	if e.ModelRouter != nil {
		var snapshot *modelrouter.Snapshot
		if hasRunCtx {
			snapshot = runCtx.RouteSnapshot
		}
		if snapshot == nil {
			snapshot = e.ModelRouter.Snapshot()
		}
		target, err := snapshot.Resolve(modelrouter.WorkloadDialogue, runCtx.RouteScope)
		if err != nil {
			if errors.Is(err, modelrouter.ErrDisabled) {
				return AgentRunResult{Silent: true, SilenceReason: "route_disabled"}
			}
			return AgentRunResult{
				Content:   e.Log().ReportError(logs.LLM_RESPONSE, "LLM 响应失败：模型路由错误", err, runCtx.SessionID),
				Error:     err,
				LLMFailed: true,
			}
		}
		modelName = target.UpstreamModel
	}

	if err := e.activateRequestedSkill(ctx, messages); err != nil {
		return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "技能激活失败", err, runCtx.SessionID), Error: err}
	}
	if runCtx.Turn != nil && !runCtx.Proactive && !runCtx.Turn.completion {
		runCtx.Turn.openBatchGate()
	}

	if len(runCtx.DialogueAttachments) > 0 {
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "user" {
				r.messages = slices.Clone(messages)
				r.messages[i].dialogueAttachmentOrigin = true
				break
			}
		}
	}

	r.modelName = modelName
	loop := agent.Engine{
		MaxIterations:         e.EffectiveMaxIterations(),
		MaxExtraIterations:    4, // Bounded policy retries.
		ContinueAfterDelivery: runCtx.Awareness,
		Model:                 r.callModel,
		Hooks: agent.Hooks{
			Prepare: r.prepare, Interrupted: runCanceled,
			Append: r.appendMessage, Reply: r.reviewReply, AfterBatch: r.afterBatch,
		},
	}
	return r.result(loop.Run(ctx))
}

func dialogueToolCall(tc core.ToolCall) ToolCall {
	return ToolCall{ID: tc.ID, Type: tc.Type, Function: ToolCallFunction(tc.Function)}
}

func (r *dialogueRun) appendMessage(msg core.ChatMessage, historyRef string) {
	m := ChatMessage{Role: string(msg.Role), Content: msg.Content, ProviderState: msg.ProviderState, ToolHistoryRefID: historyRef}
	if msg.Role == core.RoleTool {
		m.ToolCallID = msg.ToolCallID
		m.policyOwner, r.policyReplies[0], r.policyReplies[1] = r.policyReplies[0], r.policyReplies[1], nil
	}
	for _, call := range msg.ToolCalls {
		m.ToolCalls = append(m.ToolCalls, dialogueToolCall(call))
	}
	r.messages = append(r.messages, m)
}

// result maps terminal control decisions to the historical facade. In
// particular a normal iteration limit is an error reply, not an Error value.
func (r *dialogueRun) result(out agent.Result) AgentRunResult {
	result := AgentRunResult{Content: out.Content, Error: out.Error, FinalMessage: out.FinalMessage,
		OutputBlocked: out.OutputBlocked, MemoryWritten: out.MemoryWritten, Usage: out.Usage}
	log, session := r.engine.Log(), r.runCtx.SessionID
	switch out.Decision {
	case agent.Silent, agent.Cancel:
		result.Silent, result.SilenceReason = true, out.Reason
		result.StaySilentCalled = out.Reason == StaySilentToolName
	case agent.Ban:
		result.Banned = true
	case agent.ModelFailure:
		result.LLMFailed = true
		result.Content = log.ReportError(logs.LLM_RESPONSE, "LLM 响应失败："+llmErrorType(out.Error), out.Error, session)
	case agent.SettlementFailure:
		result.Content = log.ReportError(logs.SYSTEM, "计费结算失败：已终止后续工具执行", out.Error, session)
	case agent.EmptyTruncation:
		result.LLMFailed = true
		result.Content = log.ReportError(logs.LLM_RESPONSE, "LLM 响应失败：模型达到输出长度上限，未能生成可见回复", out.Error, session)
	case agent.Exhausted:
		if r.runCtx.Proactive {
			result.Silent, result.Error = true, ErrMaxIterationsReached
		} else {
			result.Content = log.ReportError(logs.SYSTEM, "智能体运行失败：达到最大迭代次数，未能得出最终答案", ErrMaxIterationsReached, session)
		}
	}
	return result
}

// Finalize exactly once, including routing/skill failures. Public history and
// delivery already belong to the adapter; only the private checkpoint is saved.
func (r *dialogueRun) finalize(ctx context.Context, result *AgentRunResult, memoryWritten bool) {
	e, runCtx := r.engine, r.runCtx
	if r.hasRunCtx && runCtx.Turn != nil {
		runCtx.Turn.session.updateDialogueBatchNotice(runCtx.Turn, runCtx.SecurityNotice)
	}
	result.MemoryWritten = runCtx.Turn.memoryState(result.MemoryWritten || memoryWritten)
	if runCtx.Turn != nil {
		result.Transcript = completeInterruptedTranscript(r.messages, r.startedTools)
		for i := range result.Transcript {
			result.Transcript[i].dialogueAttachmentOrigin = false
		}
		runCtx.Turn.saveTranscript(result.Transcript)
	}
	if r.billingActive {
		if e.waitBilling(ctx, runCtx.Billing) {
			result.Usage = runCtx.Billing.Usage()
		}
	}
	if runCanceled(ctx) {
		result.Content = ""
		result.FinalMessage = nil
		result.Silent = true
		result.SilenceReason = "canceled"
		result.Error = context.Canceled
		result.LLMFailed = false
	}
	if !runCtx.Mock {
		result.deliveryRef = r.events.DeliveryRef()
	}
	r.events.Complete(result.Error != nil)
}

// ObserveFinalACK is called once per confirmed final platform action, not per
// content segment. Tool ACKs belong to deliverToolResult instead.
func (e *Engine) ObserveFinalACK(result *AgentRunResult) {
	e.observations.Confirm(result.deliveryRef)
}

func (r *dialogueRun) epochChanged() bool {
	run := r.runCtx
	if !r.hasRunCtx || run.SessionID == "" || run.Epoch == 0 || r.engine.SessionManager == nil {
		return false
	}
	session, ok := r.engine.SessionManager.Get(run.SessionID)
	if !ok {
		return false
	}
	s, ok := session.(*SessionContext)
	return ok && s.Epoch() != run.Epoch
}

func (r *dialogueRun) validateIteration(ctx context.Context) agent.Control {
	if runCanceled(ctx) {
		return agent.Canceled()
	}
	if err := r.engine.securityAccess(r.runCtx); err != nil {
		return agent.Control{Decision: agent.Silent, Reason: "security_block", Error: err}
	}
	if runCanceled(ctx) {
		return agent.Canceled()
	}
	if r.epochChanged() {
		return agent.Control{Decision: agent.Cancel, Reason: "epoch_changed", Error: errors.New("session epoch invalidated"), OmitUsage: true}
	}
	return agent.Control{}
}
