package llm

import (
	"context"
	"errors"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// dialogueRun holds only the host state for this call. No request, transcript,
// delivery credit or mutable policy state is installed on the shared Engine.
type dialogueRun struct {
	dialogueServices
	runCtx                            RunContext
	hasRunCtx                         bool
	billingActive                     bool
	turnUsage                         core.Usage // Successful calls in this service invocation only.
	rejectedUsage                     core.Usage // One terminal model call rejected after execution.
	modelName                         string
	messages                          []ChatMessage
	startedTools                      map[string]bool
	specificReplyEchoes               proactive.ReplyEchoGuard
	refreshPromptPending              bool
	forcedSleepGuidance, toolActivity string
	policy                            policyTurn
	requestedPair                     *policyProvider
	policyReplies                     [2]*byte // ordered annotations for a single or paired dispatch
}

func (e *Engine) runLoopWithResult(ctx context.Context, messages []ChatMessage) (result AgentRunResult) {
	runCtx, hasRunCtx := RunContextFromContext(ctx)
	if e.Models != nil {
		needsSnapshot := runCtx.RouteSnapshot == nil
		ctx = e.pinModelSnapshot(ctx, &runCtx)
		if needsSnapshot && hasRunCtx {
			ctx = context.WithValue(ctx, runContextKey{}, runCtx)
		}
	}
	r := &dialogueRun{dialogueServices: dialogueServices{engine: e, events: e.observations.StartRun()},
		runCtx: runCtx, hasRunCtx: hasRunCtx, messages: messages,
		billingActive: e.billingEnabledFor(runCtx, hasRunCtx), startedTools: make(map[string]bool)}
	memoryWritten := runCtx.Turn.memoryState(false)
	defer r.finalize(ctx, &result, memoryWritten)
	modelName := e.ModelName
	if e.Models != nil {
		_, target, err := e.Models.ResolveForTurn(ctx, modelservice.WorkloadDialogue, runCtx.RouteScope)
		if err != nil {
			if runCanceled(ctx) {
				e.retainInterruptedSkillInput(runCtx, messages)
				return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
			}
			if errors.Is(err, modelservice.ErrDisabled) {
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

	// Routing may have waited past revocation or a session reset. Validate
	// before changing skill state, including inputs queued by a prior turn.
	if e.skillPolicy() != nil {
		if stop := r.validateIteration(ctx); stop.Decision != agent.Continue {
			if stop.Reason == "canceled" {
				e.retainInterruptedSkillInput(runCtx, messages)
			}
			return r.result(agent.Result{Control: stop})
		}
	}
	if err := e.activateRequestedSkill(ctx, messages); err != nil {
		var denied *deniedIteration
		if errors.As(err, &denied) {
			return r.result(agent.Result{Control: denied.stop})
		}
		if runCanceled(ctx) {
			return r.result(agent.Result{Control: agent.Canceled()})
		}
		return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "技能激活失败", err, runCtx.SessionID), Error: err}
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
	result := AgentRunResult{Content: out.Content, Error: out.Error, finalMessage: out.FinalMessage,
		OutputBlocked: out.OutputBlocked, MemoryWritten: out.MemoryWritten, Usage: out.Usage}
	if r.runCtx.dialogue != nil {
		result.Usage = r.turnUsage
	}
	if r.runCtx.dialogue != nil || !out.OmitUsage {
		result.Usage.PromptTokens += r.rejectedUsage.PromptTokens
		result.Usage.CompletionTokens += r.rejectedUsage.CompletionTokens
		result.Usage.TotalTokens += r.rejectedUsage.TotalTokens
	}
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
		// The service must not present a local iteration notice as an answer.
		// Legacy direct adapters still get their original rendered notice.
		if r.runCtx.Proactive || r.runCtx.dialogue != nil {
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
	result.MemoryWritten = runCtx.Turn.memoryState(result.MemoryWritten || memoryWritten)
	if runCtx.Turn != nil {
		result.Transcript = completeInterruptedTranscript(r.messages, r.startedTools)
		for i := range result.Transcript {
			result.Transcript[i].dialogueAttachmentOrigin = false
		}
		runCtx.Turn.saveTranscript(result.checkpoint())
	}
	// Settle for both paths. Only legacy adapters report the whole task chain.
	if r.billingActive && e.Billing().Wait(ctx, runCtx.Billing) && runCtx.dialogue == nil {
		result.Usage = runCtx.Billing.Usage()
	}
	// Receipt I/O can outlive the actor's access or the model generation.
	// Keep the ledger and any real tool deliveries, never a rejected draft.
	var stop agent.Control
	if r.billingActive && !result.Banned && (result.Content != "" || result.finalMessage != nil) {
		stop = r.validateIteration(ctx)
	}
	switch {
	case runCanceled(ctx):
		result.discardDraft("canceled", context.Canceled)
	case stop.Reason == "security_block" && (result.OutputBlocked || result.finalMessage != nil):
		// A failed access store must not erase the trusted rejection notice.
		// Never retain the draft or authorize a send to a locked principal.
		notice := result.Content
		if !result.OutputBlocked {
			gate, _ := e.securityGate(runCtx)
			notice = gate.RejectResponse(nil, stop.Error)
		}
		result.discardDraft(stop.Reason, stop.Error)
		if !errors.Is(stop.Error, security.ErrLocked) && !r.epochChanged() && !runCanceled(ctx) {
			result.Content, result.OutputBlocked, result.Silent = notice, true, false
			result.SilenceReason, result.Error = "", nil
		}
	case stop.Decision != agent.Continue:
		result.discardDraft(stop.Reason, stop.Error)
	case result.finalMessage != nil && runCtx.modelRetired():
		result.discardDraft("model_retired", pluginlife.ErrRetired)
	}
	if result.OutputBlocked && result.finalMessage != nil {
		// Keep only the trusted rejection notice, never the unreviewed draft
		// or its native continuation state, even on an exempt turn.
		result.Transcript = result.checkpoint()
		result.finalMessage = nil
	}
	if !runCtx.Mock {
		result.deliveryRef = r.events.DeliveryRef()
	}
	r.events.Complete(result.Error != nil)
}

// The loop appends the model draft just before evaluating the final reply.
// Both a finished answer and the fallback silence marker are unconfirmed.
// Identify them by the terminal decision, never by a provider-supplied role.
func (result *AgentRunResult) checkpoint() []ChatMessage {
	if n := len(result.Transcript); n > 0 && (result.finalMessage != nil || result.SilenceReason == "provider_fallback") {
		return result.Transcript[: n-1 : n-1]
	}
	return result.Transcript
}

func (result *AgentRunResult) discardDraft(reason string, err error) {
	result.Transcript = result.checkpoint()
	result.Content, result.finalMessage = "", nil
	result.Silent, result.SilenceReason = true, reason
	result.Error, result.LLMFailed = err, false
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

func (e *Engine) validateAccess(ctx context.Context, run RunContext) agent.Control {
	if runCanceled(ctx) {
		return agent.Canceled()
	}
	err := e.securityAccessContext(ctx, run)
	if runCanceled(ctx) {
		return agent.Canceled()
	}
	if err != nil {
		return agent.Control{Decision: agent.Silent, Reason: "security_block", Error: err}
	}
	return agent.Control{}
}

func (r *dialogueRun) validateIteration(ctx context.Context) agent.Control {
	if stop := r.engine.validateAccess(ctx, r.runCtx); stop.Decision != agent.Continue {
		return stop
	}
	if r.epochChanged() {
		return agent.Control{Decision: agent.Cancel, Reason: "epoch_changed", Error: errors.New("session epoch invalidated"), OmitUsage: true}
	}
	return agent.Control{}
}
