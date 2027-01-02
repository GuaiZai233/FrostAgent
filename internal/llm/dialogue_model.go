package llm

import (
	"context"
	"errors"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

type deniedIteration struct{ stop agent.Control }

func (d *deniedIteration) Error() string { return d.stop.Reason }

// callModel uses the existing provider and settlement worker. The worker owns
// the reservation even if this run stops waiting for an in-flight request.
func (r *dialogueRun) callModel(ctx context.Context, i int, chatReq core.ChatRequest) agent.ModelResult {
	e, runCtx := r.engine, r.runCtx
	modelName := chatReq.Model
	fail := func(content string, err error) agent.ModelResult {
		return agent.ModelResult{Control: agent.Control{Decision: agent.Failure, Content: content, Error: err}}
	}

	var state *BillingRunState
	if r.billingActive {
		state = runCtx.Billing
	}
	access := func(check context.Context) error {
		if stop := r.validateIteration(check); stop.Decision != agent.Continue {
			return &deniedIteration{stop}
		}
		if runCanceled(ctx) {
			return context.Canceled
		}
		return check.Err()
	}
	call, err := e.Billing().PrepareWithAccess(ctx, state, e.Provider, chatReq, fmt.Sprintf("iter %d", i+1), access)
	if err != nil {
		var denied *deniedIteration
		if errors.As(err, &denied) {
			return agent.ModelResult{Control: denied.stop}
		}
		// A lock during a failed reservation also suppresses the billing notice.
		if stop := r.validateIteration(ctx); stop.Decision != agent.Continue {
			return agent.ModelResult{Control: stop}
		}
		var refusal *agentservice.InsufficientFunds
		if errors.As(err, &refusal) {
			msg := billing.FormatInsufficientFundsMessage(refusal.BalanceMinor)
			if i > 0 {
				msg = "对话中断：" + msg
			}
			return fail(e.Log().ReportError(logs.SYSTEM, msg, billing.ErrInsufficientFunds, runCtx.SessionID), billing.ErrInsufficientFunds)
		}
		if cause, ok := agentservice.BillingCause(err); ok {
			return fail(e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID), cause)
		}
		return agent.ModelResult{Control: agent.Control{Decision: agent.ModelFailure, Error: err}}
	}
	defer call.Cancel()
	if r.billingActive {
		if stop := r.validateIteration(ctx); stop.Decision != agent.Continue {
			return agent.ModelResult{Control: stop}
		}
	}
	if sess := e.promptTraceSession(ctx); sess != nil && !(r.hasRunCtx && (runCtx.Mock || runCtx.TempChat != nil)) {
		sess.SetLastActualRequest(runCtx.Epoch, modelName, chatReq)
	}
	resp, err, commitErr := call.Chat(runCanceled)
	if err != nil {
		var rejected *agentservice.RejectedResponse
		if errors.As(err, &rejected) {
			r.rejectedUsage = rejected.Usage()
		}
		var denied *deniedIteration
		if errors.As(err, &denied) {
			if denied.stop.Reason == "security_block" && rejected != nil {
				if gate, ok := e.securityGate(runCtx); ok {
					notice := gate.RejectResponse(rejected, denied.stop.Error)
					if !r.billingActive || !errors.Is(denied.stop.Error, security.ErrLocked) {
						return agent.ModelResult{Control: agent.Control{Decision: agent.Finish, Content: notice, OutputBlocked: true}}
					}
				}
			}
			return agent.ModelResult{Control: denied.stop}
		}
		return agent.ModelResult{Control: agent.Control{Decision: agent.ModelFailure, Error: err}}
	}
	// The legacy loop can omit usage when interrupted, even after settlement.
	// Record successful service calls before the next cancellation check.
	if runCtx.dialogue != nil && resp.Usage != nil {
		r.turnUsage.PromptTokens += resp.Usage.PromptTokens
		r.turnUsage.CompletionTokens += resp.Usage.CompletionTokens
		r.turnUsage.TotalTokens += resp.Usage.TotalTokens
	}
	return agent.ModelResult{Response: resp, SettlementError: commitErr}
}
