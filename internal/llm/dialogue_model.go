package llm

import (
	"context"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// callModel uses the existing provider and settlement worker. The worker owns
// the reservation even if this run stops waiting for an in-flight request.
func (r *dialogueRun) callModel(ctx context.Context, i int, chatReq core.ChatRequest) agent.ModelResult {
	e, runCtx := r.engine, r.runCtx
	coreMsgs, modelTools, modelName := chatReq.Messages, chatReq.Tools, chatReq.Model
	fail := func(content string, err error) agent.ModelResult {
		return agent.ModelResult{Control: agent.Control{Decision: agent.Failure, Content: content, Error: err}}
	}

	if runCtx.Turn != nil {
		if !runCtx.Turn.waitForEndpointHold(ctx) {
			return agent.ModelResult{Control: agent.Canceled()}
		}
		// Access or the session epoch may have changed during the quiet window.
		// Re-check before reserving credit or entering the provider worker.
		if abort := r.validateIteration(ctx); abort.Decision != agent.Continue {
			return agent.ModelResult{Control: abort}
		}
	}

	var reservationID string
	if r.billingActive {
		reservation, err := e.reserveLLMCall(e.Context(), runCtx, modelName, coreMsgs, modelTools, fmt.Sprintf("iter %d", i+1))
		if err != nil {
			return fail(e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID), billingCause(err))
		}
		if reservation.Insufficient {
			var replyMsg string
			if i == 0 {
				replyMsg = billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
			} else {
				replyMsg = "对话中断：" + billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
			}
			return fail(e.Log().ReportError(logs.SYSTEM, replyMsg, billing.ErrInsufficientFunds, runCtx.SessionID), billing.ErrInsufficientFunds)
		}
		reservationID = reservation.ID
	}

	if sess := e.promptTraceSession(ctx); sess != nil && !(r.hasRunCtx && (runCtx.Mock || runCtx.TempChat != nil)) {
		sess.SetLastActualRequest(runCtx.Epoch, modelName, chatReq)
	}

	var callBilling *BillingRunState
	if r.billingActive {
		callBilling = runCtx.Billing
	}
	var provider core.LLMProvider = e.Provider
	if runCtx.Turn != nil {
		provider = trackedDialogueProvider{LLMProvider: provider, turn: runCtx.Turn}
	}
	resp, err, commitErr := e.chatAndSettle(ctx, provider, chatReq, reservationID, callBilling)
	if err != nil {
		return agent.ModelResult{Control: agent.Control{Decision: agent.ModelFailure, Error: err}}
	}
	return agent.ModelResult{Response: resp, SettlementError: commitErr}
}

// trackedDialogueProvider binds the lane's in-flight counter to the real
// provider call executed by chatAndSettle's worker. Billing reservations and
// settlement cannot make a request look like an interrupted endpoint call.
type trackedDialogueProvider struct {
	core.LLMProvider
	turn *SessionTurn
}

func (p trackedDialogueProvider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	if !p.turn.beginModelCall() {
		return nil, context.Canceled
	}
	completed := false
	defer func() { p.turn.endModelCall(completed) }()
	resp, err := p.LLMProvider.Chat(ctx, req)
	completed = err == nil && resp != nil && ctx.Err() == nil && !p.turn.Interrupted()
	return resp, err
}
