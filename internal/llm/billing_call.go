package llm

import "github.com/GuaiZai233/FrostAgent/internal/agentservice"

// Compatibility names for the existing dialogue and subagent inputs.
type BillingRunState = agentservice.BillingRunState
type BillingReceipt = agentservice.BillingReceipt

func (e *Engine) Billing() agentservice.Billing {
	return agentservice.NewBilling(e.BillingClient, e.BillingConfig, e.Log()).TrackWorkers(e.agentRun)
}

// billingEnabledFor reports whether model calls in this run are billed.
func (e *Engine) billingEnabledFor(runCtx RunContext, hasRunCtx bool) bool {
	return hasRunCtx && !runCtx.Mock && runCtx.Billing != nil && runCtx.Billing.BillingActive && e.BillingClient != nil && e.BillingConfig.Enabled
}
