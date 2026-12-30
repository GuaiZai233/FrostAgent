package agentservice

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

// billingReserveError is a fail-closed billing failure. The message keeps the
// stage and call label for logs; Unwrap returns the original cause.
type billingReserveError struct {
	msg   string
	cause error
}

func (e *billingReserveError) Error() string { return fmt.Sprintf("%s: %v", e.msg, e.cause) }
func (e *billingReserveError) Unwrap() error { return e.cause }

// BillingCause distinguishes a failed reservation from a model selection
// failure that happened before (or instead of) a charge.
func BillingCause(err error) (error, bool) {
	var reserveErr *billingReserveError
	if errors.As(err, &reserveErr) {
		return reserveErr.cause, true
	}
	return nil, false
}

// InsufficientFunds is a refusal with the actual balance for the caller's
// existing message. No model call is issued for a refusal.
type InsufficientFunds struct{ BalanceMinor int64 }

func (*InsufficientFunds) Error() string { return billing.ErrInsufficientFunds.Error() }
func (*InsufficientFunds) Unwrap() error { return billing.ErrInsufficientFunds }

func (b Billing) reservationRequest(ctx context.Context, state *BillingRunState, request core.ChatRequest, price billing.ModelPrice, label string) (billing.LLMReserveRequest, error) {
	if !state.BillingActive || b.client == nil || !b.config.Enabled {
		return billing.LLMReserveRequest{}, &billingReserveError{msg: label, cause: errors.New("billing unavailable for charged request")}
	}
	outputTokens := b.config.MaxOutputTokens
	if request.BoundedOutput && request.MaxTokens > 0 {
		outputTokens = request.MaxTokens
	}
	amountMinor, err := billing.EstimateReservationAmount(
		request.Model,
		request.Messages,
		request.Tools,
		outputTokens,
		b.config.SafetyMultiplier,
		price,
	)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return billing.LLMReserveRequest{}, ctxErr
	}
	if err != nil {
		return billing.LLMReserveRequest{}, &billingReserveError{msg: fmt.Sprintf("计费预估失败 (fail-closed, %s)", label), cause: err}
	}
	if amountMinor < 1 {
		amountMinor = 1
	}

	platform := strings.TrimSpace(state.Platform)
	if platform == "" {
		platform = "qq"
	}
	taskID := strings.TrimSpace(state.TaskID)
	if taskID == "" {
		if state.ExternalID != "" {
			taskID = fmt.Sprintf("%s_%s_%d", platform, state.ExternalID, time.Now().UnixNano())
		} else {
			taskID = fmt.Sprintf("%s_anon_%d", platform, time.Now().UnixNano())
		}
	}
	req := billing.LLMReserveRequest{
		Platform: platform, ExternalID: state.ExternalID, DisplayName: state.DisplayName,
		TaskID: taskID, AmountMinor: amountMinor,
	}
	state.numberReservation(&req)
	return req, nil
}

func (state *BillingRunState) numberReservation(req *billing.LLMReserveRequest) {
	index := state.NextCall()
	req.CallID = fmt.Sprintf("call_%s_%d", req.TaskID, index)
	req.IdempotencyKey = fmt.Sprintf("res_%s_%s_%d", req.Platform, req.TaskID, index)
}

func (b Billing) reserve(ctx context.Context, state *BillingRunState, reserveReq billing.LLMReserveRequest, label string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx = context.WithoutCancel(ctx)
	bCtx, bCancel := context.WithTimeout(ctx, b.config.Timeout)
	res, err := b.client.ReserveLLM(bCtx, reserveReq)
	bCancel()

	if err != nil {
		if errors.Is(err, billing.ErrInsufficientFunds) {
			b.log.Warn(logs.SYSTEM, fmt.Sprintf("用户 [%s] 雪花余额不足，停止思考循环 (%s)", state.ExternalID, label))
			var balMinor int64
			balanceCtx, cancel := context.WithTimeout(ctx, b.config.Timeout)
			defer cancel()
			if balance, err := b.client.Balance(balanceCtx, state.Platform, state.ExternalID); err == nil && balance != nil {
				balMinor = balance.BalanceMinor
			}
			state.setBalance(balMinor, false)
			return "", &InsufficientFunds{BalanceMinor: balMinor}
		}
		return "", &billingReserveError{msg: fmt.Sprintf("Alcyone 计费服务预扣款失败 (fail-closed, %s)", label), cause: err}
	}

	if res == nil {
		return "", &billingReserveError{msg: fmt.Sprintf("Alcyone 计费服务返回了空的预扣款结果 (fail-closed, %s)", label), cause: errors.New("empty reservation result")}
	}
	if res.Decision == billing.DecisionInsufficient {
		b.log.Warn(logs.SYSTEM, fmt.Sprintf("用户 [%s] 雪花余额不足 (%d minor)，停止思考循环 (%s)", state.ExternalID, res.BalanceMinor, label))
		return "", &InsufficientFunds{BalanceMinor: res.BalanceMinor}
	}

	// Only an explicit welcome grant or a reservation that can be settled
	// lets the call proceed. Anything else would run the model unbilled.
	var reservation string
	switch {
	case res.Decision == billing.DecisionWelcome:
	case res.Decision == billing.DecisionReserved && strings.TrimSpace(res.ReservationID) != "":
		reservation = res.ReservationID
	default:
		return "", &billingReserveError{
			msg:   fmt.Sprintf("Alcyone 计费服务返回了无效的预扣款结果 (fail-closed, %s)", label),
			cause: fmt.Errorf("decision=%q reservation_id=%q", res.Decision, res.ReservationID),
		}
	}
	state.setBalance(res.BalanceMinor, res.Decision == billing.DecisionWelcome)
	return reservation, nil
}
