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
)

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
	call, err := e.Billing().Prepare(ctx, state, e.Provider, chatReq, fmt.Sprintf("iter %d", i+1))
	if err != nil {
		if runCanceled(ctx) {
			return agent.ModelResult{Control: agent.Canceled()}
		}
		var refusal *agentservice.InsufficientFunds
		if errors.As(err, &refusal) {
			msg := billing.FormatInsufficientFundsMessage(refusal.BalanceMinor)
			if i > 0 {
				msg = "对话中断：" + msg
			}
			return fail(e.Log().ReportError(logs.SYSTEM, msg, billing.ErrInsufficientFunds, runCtx.SessionID), billing.ErrInsufficientFunds)
		}
		return fail(e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID), agentservice.BillingCause(err))
	}
	defer call.Cancel()
	if r.billingActive {
		// A slow reservation can outlive the actor's access or session epoch.
		if stop := r.validateIteration(ctx); stop.Decision != agent.Continue {
			return agent.ModelResult{Control: stop}
		}
	}

	if sess := e.promptTraceSession(ctx); sess != nil && !(r.hasRunCtx && (runCtx.Mock || runCtx.TempChat != nil)) {
		sess.SetLastActualRequest(runCtx.Epoch, modelName, chatReq)
	}

	resp, err, commitErr := call.Chat(runCanceled)
	if err != nil {
		return agent.ModelResult{Control: agent.Control{Decision: agent.ModelFailure, Error: err}}
	}
	return agent.ModelResult{Response: resp, SettlementError: commitErr}
}
