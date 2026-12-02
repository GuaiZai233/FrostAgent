package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// llmReservation is the outcome of reserving one billed model call.
type llmReservation struct {
	// ID is empty for welcome grants, which need no settlement.
	ID string
	// Insufficient reports that the user cannot pay for the call. BalanceMinor
	// then holds the balance to show in the refusal.
	Insufficient bool
	BalanceMinor int64
}

// billingReserveError is a fail-closed billing failure. The message keeps the
// stage and call label for logs; Unwrap returns the original cause.
type billingReserveError struct {
	msg   string
	cause error
}

func (e *billingReserveError) Error() string { return fmt.Sprintf("%s: %v", e.msg, e.cause) }
func (e *billingReserveError) Unwrap() error { return e.cause }

// billingCause returns the original error behind a reservation failure.
func billingCause(err error) error {
	var reserveErr *billingReserveError
	if errors.As(err, &reserveErr) {
		return reserveErr.cause
	}
	return err
}

// billingEnabledFor reports whether model calls in this run are billed.
func (e *Engine) billingEnabledFor(runCtx RunContext, hasRunCtx bool) bool {
	return hasRunCtx && !runCtx.Mock && runCtx.Billing != nil && runCtx.Billing.BillingActive && e.BillingClient != nil && e.BillingConfig.Enabled
}

// reserveLLMCall reserves funds for one model call before it is sent. ctx
// bounds the reservation request together with the billing timeout, so a
// subagent run cannot outlive its own deadline while reserving. label
// identifies the call in logs (for example "iter 3"). It is shared by the
// dialogue loop and subagent runs so both follow the same fail-closed rules.
func (e *Engine) reserveLLMCall(ctx context.Context, runCtx RunContext, modelName string, msgs []core.ChatMessage, tools []core.Tool, label string) (llmReservation, error) {
	amountMinor, err := billing.EstimateReservationAmount(
		modelName,
		msgs,
		tools,
		e.BillingConfig.MaxOutputTokens,
		e.BillingConfig.SafetyMultiplier,
		e.BillingConfig.Price(modelName),
	)
	if err != nil {
		return llmReservation{}, &billingReserveError{msg: fmt.Sprintf("计费预估失败 (fail-closed, %s)", label), cause: err}
	}
	if amountMinor < 1 {
		amountMinor = 1
	}

	platform := strings.TrimSpace(runCtx.Billing.Platform)
	if platform == "" {
		platform = "qq"
	}
	taskID := strings.TrimSpace(runCtx.Billing.TaskID)
	if taskID == "" {
		if runCtx.Billing.ExternalID != "" {
			taskID = fmt.Sprintf("%s_%s_%d", platform, runCtx.Billing.ExternalID, time.Now().UnixNano())
		} else {
			taskID = fmt.Sprintf("%s_anon_%d", platform, time.Now().UnixNano())
		}
	}
	callIndex := runCtx.Billing.NextCall()
	callID := fmt.Sprintf("call_%s_%d", taskID, callIndex)
	idempotencyKey := fmt.Sprintf("res_%s_%s_%d", platform, taskID, callIndex)

	reserveReq := billing.LLMReserveRequest{
		Platform:       platform,
		ExternalID:     runCtx.Billing.ExternalID,
		DisplayName:    runCtx.Billing.DisplayName,
		TaskID:         taskID,
		CallID:         callID,
		AmountMinor:    amountMinor,
		IdempotencyKey: idempotencyKey,
	}

	bCtx, bCancel := context.WithTimeout(ctx, e.BillingConfig.Timeout)
	res, err := e.BillingClient.ReserveLLM(bCtx, reserveReq)
	bCancel()

	if err != nil {
		if errors.Is(err, billing.ErrInsufficientFunds) {
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%s] 雪花余额不足，停止思考循环 (%s)", runCtx.Billing.ExternalID, label))
			var balMinor int64 = 0
			if cCtx, cCancel := context.WithTimeout(ctx, e.BillingConfig.Timeout); cCancel != nil {
				if bRes, bErr := e.BillingClient.Balance(cCtx, runCtx.Billing.Platform, runCtx.Billing.ExternalID); bErr == nil && bRes != nil {
					balMinor = bRes.BalanceMinor
				}
				cCancel()
			}
			runCtx.Billing.setBalance(balMinor, false)
			return llmReservation{Insufficient: true, BalanceMinor: balMinor}, nil
		}
		return llmReservation{}, &billingReserveError{msg: fmt.Sprintf("Alcyone 计费服务预扣款失败 (fail-closed, %s)", label), cause: err}
	}

	if res == nil {
		return llmReservation{}, &billingReserveError{msg: fmt.Sprintf("Alcyone 计费服务返回了空的预扣款结果 (fail-closed, %s)", label), cause: errors.New("empty reservation result")}
	}
	if res.Decision == billing.DecisionInsufficient {
		e.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%s] 雪花余额不足 (%d minor)，停止思考循环 (%s)", runCtx.Billing.ExternalID, res.BalanceMinor, label))
		return llmReservation{Insufficient: true, BalanceMinor: res.BalanceMinor}, nil
	}

	// Only an explicit welcome grant or a reservation that can be settled
	// lets the call proceed. Anything else would run the model unbilled.
	var reservation llmReservation
	switch {
	case res.Decision == billing.DecisionWelcome:
	case res.Decision == billing.DecisionReserved && strings.TrimSpace(res.ReservationID) != "":
		reservation.ID = res.ReservationID
	default:
		return llmReservation{}, &billingReserveError{
			msg:   fmt.Sprintf("Alcyone 计费服务返回了无效的预扣款结果 (fail-closed, %s)", label),
			cause: fmt.Errorf("decision=%q reservation_id=%q", res.Decision, res.ReservationID),
		}
	}
	runCtx.Billing.setBalance(res.BalanceMinor, res.Decision == billing.DecisionWelcome)
	return reservation, nil
}
