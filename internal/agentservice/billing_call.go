package agentservice

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// PreparedCall binds one model request to its reservation. Copies share the
// same claim. After preparation the caller must either Chat or Cancel.
type PreparedCall struct {
	call *pendingCall
	stop func() bool
}

type pendingCall struct {
	claimed     atomic.Bool
	finished    chan struct{}
	holdClosed  bool // read only after finished closes
	ctx         context.Context
	billing     Billing
	state       *BillingRunState
	reservation string
	price       billing.ModelPrice
	provider    core.LLMProvider
	available   func() bool
	request     core.ChatRequest
}

// Prepare binds the turn context (including its model snapshot) before any
// billing I/O. Only the trusted caller can select an exempt call (nil state).
// It transfers ownership of the request and all referenced data to the worker.
func (b Billing) Prepare(ctx context.Context, state *BillingRunState, provider core.LLMProvider, request core.ChatRequest, label string) (PreparedCall, error) {
	if err := ctx.Err(); err != nil {
		return PreparedCall{}, err
	}
	ctx, available, err := modelservice.BindChat(ctx, provider, &request)
	if err != nil {
		return PreparedCall{}, err
	}
	if err := ctx.Err(); err != nil {
		return PreparedCall{}, err
	}
	call := &pendingCall{ctx: ctx, billing: b, state: state, provider: provider, available: available, request: request}
	if state == nil {
		return PreparedCall{call: call}, nil
	}
	// Finish reading the prompt and assigning the idempotency key before
	// a canceled caller can return and let its successor take over.
	call.price = b.config.Price(request.Model)
	reserveReq, err := b.reservationRequest(ctx, state, request, call.price, label)
	if err != nil {
		return PreparedCall{}, err
	}
	// Track the entire interval from reservation through settlement.
	prior := state.beginCall(call)
	done := make(chan error)
	go func() {
		// Don't abort a reservation whose ID we still need to release. The
		// billing timeout still applies. The unbuffered handoff gives the
		// waiting turn or the release worker sole ownership of the result.
		id, err := call.reserve(reserveReq, label, prior)
		call.reservation = id
		if err != nil {
			call.endCall()
		}
		select {
		case done <- err:
		case <-ctx.Done():
			if err == nil {
				call.cancel()
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			return PreparedCall{}, err
		}
		return PreparedCall{call: call, stop: context.AfterFunc(ctx, call.cancel)}, nil
	case <-ctx.Done():
		return PreparedCall{}, ctx.Err()
	}
}

func (c *pendingCall) reserve(req billing.LLMReserveRequest, label string, prior []*pendingCall) (string, error) {
	if c.available != nil && !c.available() {
		return "", pluginlife.ErrRetired
	}
	id, err := c.billing.reserve(c.ctx, c.state, req, label)
	if !errors.Is(err, billing.ErrInsufficientFunds) || len(prior) == 0 {
		return id, err
	}
	// A canceled turn may still have a hold at the billing service. Only
	// retry an explicit refusal, once, after a real hold has been closed.
	closed := false
	for _, old := range prior {
		select {
		case <-old.finished:
			closed = closed || old.holdClosed
		case <-c.ctx.Done():
			return "", c.ctx.Err()
		}
	}
	if !closed {
		return "", err
	}
	if c.available != nil && !c.available() {
		return "", pluginlife.ErrRetired
	}
	if err := c.ctx.Err(); err != nil {
		return "", err
	}
	c.state.numberReservation(&req)
	return c.billing.reserve(c.ctx, c.state, req, label)
}

// Cancel releases an unused hold. Once Chat claims it, the worker alone is
// responsible for settlement, even if the caller has already returned.
func (p PreparedCall) Cancel() {
	if p.stop != nil {
		p.stop()
	}
	if p.call != nil {
		p.call.cancel()
	}
}

func (c *pendingCall) cancel() {
	if !c.claimed.CompareAndSwap(false, true) || c.state == nil {
		return
	}
	if c.reservation == "" {
		c.endCall()
		return
	}
	go func() {
		defer c.endCall()
		c.release(billing.ReasonRequestCancelled)
	}()
}

func (c *pendingCall) release(reason string) {
	b := c.billing
	ctx, cancel := context.WithTimeout(context.Background(), b.config.Timeout)
	defer cancel()
	if released, err := b.client.ReleaseLLM(ctx, c.reservation, reason); err != nil {
		b.log.Error(logs.SYSTEM, fmt.Sprintf("释放预扣款失败 (%s): %v", c.reservation, err))
	} else if released != nil {
		c.holdClosed = true
		c.state.setBalance(released.BalanceMinor, false)
	}
}

func (c *pendingCall) settle(ctx context.Context, settlement *modelservice.Settlement, resp *core.ChatResponse, err error) error {
	usage, completed := settlement.Completed(resp, err)
	if !completed {
		if c.reservation != "" {
			reason := billing.ReasonModelFailed
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				reason = billing.ReasonRequestCancelled
			}
			c.release(reason)
		}
		return nil
	}
	state := c.state
	state.mu.Lock()
	state.usage.PromptTokens += usage.PromptTokens
	state.usage.CompletionTokens += usage.CompletionTokens
	state.usage.TotalTokens += usage.TotalTokens
	state.mu.Unlock()
	if c.reservation == "" {
		return nil // Welcome grants record usage without a hold.
	}
	b := c.billing
	amount := billing.CalculateMinorUnits(usage.PromptTokens, usage.CompletionTokens, c.price)
	commit, cancel := context.WithTimeout(context.Background(), b.config.Timeout)
	defer cancel()
	committed, err := b.client.CommitLLM(commit, c.reservation, amount)
	if err != nil {
		b.log.Error(logs.SYSTEM, fmt.Sprintf("计费结算提交失败 (%s): %v", c.reservation, err))
		return err
	}
	if committed != nil {
		c.holdClosed = true
		state.mu.Lock()
		state.TotalBilledMinor += amount
		state.LastBalanceMinor = committed.BalanceMinor
		state.IterationsBilled++
		state.mu.Unlock()
	}
	return nil
}

type admissionDenied struct{ error }

// The service strips caller context values and links its own cancellation.
// Keep direct checks of the original request before admitting either path.
func (c *pendingCall) dispatch(ctx context.Context, interrupted func(context.Context) bool, admit func(context.Context) error) (resp *core.ChatResponse, err error) {
	defer recoverProvider(&resp, &err)
	check := func(call context.Context) (err error) {
		// A caller-side guard must not fail the model plugin on panic.
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("model admission panic: %v", v)
			}
			if err != nil {
				err = &admissionDenied{err}
			}
		}()
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if interrupted != nil && interrupted(c.ctx) {
			return context.Canceled
		}
		if c.available != nil && !c.available() {
			return pluginlife.ErrRetired
		}
		if admit != nil {
			return admit(call)
		}
		return call.Err()
	}
	if c.available != nil {
		ctx = modelservice.WithChatAdmission(ctx, check)
	} else if err := check(ctx); err != nil {
		return nil, err
	}
	return c.provider.Chat(ctx, c.request)
}

// Chat returns model and settlement errors separately. The loop must check
// settlement before dispatching tools. interrupted covers trusted turn guards
// that can expire before ctx observes their cancellation.
func (p PreparedCall) Chat(interrupted func(context.Context) bool) (*core.ChatResponse, error, error) {
	return p.ChatWithAdmission(interrupted, nil)
}

// ChatWithAdmission runs the final access and checkpoint check immediately
// before provider dispatch, including after a service's route verification.
func (p PreparedCall) ChatWithAdmission(interrupted func(context.Context) bool, admit func(context.Context) error) (*core.ChatResponse, error, error) {
	c := p.call
	if p.stop != nil {
		p.stop()
	}
	if c == nil || !c.claimed.CompareAndSwap(false, true) {
		if c != nil && c.ctx.Err() != nil {
			return nil, c.ctx.Err(), nil
		}
		return nil, errors.New("no pending model call"), nil
	}
	ctx := c.ctx
	type result struct {
		response       *core.ChatResponse
		err, commitErr error
	}
	done := make(chan result, 1)
	go func() {
		if c.state != nil {
			defer c.endCall()
		}
		var resp *core.ChatResponse
		err := ctx.Err()
		if interrupted != nil && interrupted(ctx) {
			err = context.Canceled
		}
		var settlement modelservice.Settlement
		if err == nil {
			call := ctx
			if c.state != nil {
				call = settlement.WithContext(call)
			}
			resp, err = c.dispatch(call, interrupted, admit)
		}
		var denied *admissionDenied
		if errors.As(err, &denied) {
			// No model was invoked. Release in this worker without holding a
			// subagent slot. Wait still covers the outstanding reservation.
			done <- result{err: denied.error}
			if c.reservation != "" {
				c.release(billing.ReasonRequestCancelled)
			}
			return
		}
		if err == nil && resp == nil {
			err = errors.New("provider returned no response")
		}
		var commitErr error
		if c.state != nil {
			commitErr = c.settle(ctx, &settlement, resp, err)
		}
		done <- result{resp, err, commitErr}
	}()
	select {
	case value := <-done:
		if err := ctx.Err(); err != nil {
			return nil, err, nil
		}
		if interrupted != nil && interrupted(ctx) {
			return nil, context.Canceled, nil
		}
		// The model service can retire while its successful response is
		// being settled. Keep the charge, discard the draft and tool calls.
		if value.err == nil && c.available != nil && !c.available() {
			return nil, pluginlife.ErrRetired, value.commitErr
		}
		return value.response, value.err, value.commitErr
	case <-ctx.Done():
		return nil, ctx.Err(), nil
	}
}

// ChatRecovered turns a provider panic into an error so the caller's worker
// still settles or releases its reservation.
func ChatRecovered(ctx context.Context, provider core.LLMProvider, request core.ChatRequest) (resp *core.ChatResponse, err error) {
	defer recoverProvider(&resp, &err)
	return provider.Chat(ctx, request)
}

func recoverProvider(resp **core.ChatResponse, err *error) {
	if recovered := recover(); recovered != nil {
		*resp, *err = nil, fmt.Errorf("provider panic: %v", recovered)
	}
}
