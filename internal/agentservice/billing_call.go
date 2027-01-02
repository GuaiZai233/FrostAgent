package agentservice

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
	stop func()
}

type pendingCall struct {
	claimed     atomic.Bool
	leave       func()
	finished    chan struct{}
	holdClosed  bool // read only after finished closes
	ctx         context.Context
	billing     Billing
	state       *BillingRunState
	reservation string
	price       billing.ModelPrice
	provider    core.LLMProvider
	available   func() bool
	access      func(context.Context) error
	request     core.ChatRequest
}

// Prepare binds the turn context (including its model snapshot) before any
// billing I/O. Only the trusted caller can select an exempt call (nil state).
// It transfers ownership of the request and all referenced data to the worker.
func (b Billing) Prepare(ctx context.Context, state *BillingRunState, provider core.LLMProvider, request core.ChatRequest, label string) (PreparedCall, error) {
	return b.PrepareWithAccess(ctx, state, provider, request, label, nil)
}

// PrepareWithAccess verifies authority before each reservation, before model
// dispatch and before handing back a successful response. This repeatable
// guard must never consume a checkpoint.
func (b Billing) PrepareWithAccess(ctx context.Context, state *BillingRunState, provider core.LLMProvider, request core.ChatRequest, label string, access func(context.Context) error) (PreparedCall, error) {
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
	call := &pendingCall{ctx: ctx, billing: b, state: state, provider: provider, available: available, access: access, request: request}
	var reserveReq billing.LLMReserveRequest
	if state != nil {
		// Finish reading the prompt and assigning the idempotency key before
		// a canceled caller can return and let its successor take over.
		call.price = b.config.Price(request.Model)
		reserveReq, err = b.reservationRequest(ctx, state, request, call.price, label)
		if err != nil {
			return PreparedCall{}, err
		}
	}
	if b.run != nil {
		var ok bool
		call.leave, ok = b.run.Enter()
		if !ok {
			return PreparedCall{}, pluginlife.ErrRetired
		}
	}
	if state == nil {
		return call.prepared(), nil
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
			if ctx.Err() != nil {
				return PreparedCall{}, ctx.Err()
			}
			return PreparedCall{}, err
		}
		return call.prepared(), nil
	case <-ctx.Done():
		return PreparedCall{}, ctx.Err()
	}
}

// Only arm cancellation after the reservation worker hands over ownership.
// An in-flight reservation may still produce an ID that must be released.
func (c *pendingCall) prepared() PreparedCall {
	if c.state == nil && c.leave == nil {
		return PreparedCall{call: c}
	}
	if c.billing.run == nil {
		stop := context.AfterFunc(c.ctx, c.cancel)
		return PreparedCall{call: c, stop: func() { stop() }}
	}
	retire := context.AfterFunc(c.billing.run.Context(), c.cancel)
	stop := context.AfterFunc(c.ctx, func() { retire(); c.cancel() })
	return PreparedCall{call: c, stop: func() { stop(); retire() }}
}

// A native caller can supply a context independent of the plugin. Link the
// worker separately so its cleanup cannot cancel a successful handoff.
func (c *pendingCall) workerContext() (context.Context, func()) {
	if c.billing.run == nil {
		return c.ctx, func() {}
	}
	ctx, cancel := context.WithCancel(c.ctx)
	stop := context.AfterFunc(c.billing.run.Context(), cancel)
	return ctx, func() { stop(); cancel() }
}

func (c *pendingCall) reserve(req billing.LLMReserveRequest, label string, prior []*pendingCall) (string, error) {
	ctx, stop := c.workerContext()
	defer stop()
	for attempt := 0; ; attempt++ {
		if err := c.checkAdmission(ctx, nil); err != nil {
			return "", err
		}
		if attempt > 0 {
			c.state.numberReservation(&req)
		}
		id, err := c.billing.reserve(ctx, c.state, req, label)
		// Retry one explicit refusal only when an interrupted predecessor
		// actually closed a hold. Recheck access before issuing a new ID.
		if attempt > 0 || !errors.Is(err, billing.ErrInsufficientFunds) || !waitForHolds(ctx, prior) {
			return id, err
		}
	}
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
	if !c.claimed.CompareAndSwap(false, true) {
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

func (c *pendingCall) settle(ctx context.Context, usage core.Usage, completed bool, err error) error {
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

func (e *admissionDenied) Unwrap() error { return e.error }

// RejectedResponse retains the usage of a completed call that could not be
// delivered. A failed access check also identifies the review stage. No
// model text, arguments or provider state cross this boundary.
type RejectedResponse struct {
	usage   core.Usage
	cause   error
	tool    string
	hasTool bool
}

// Usage returns only the token counts of this completed call.
func (e *RejectedResponse) Usage() core.Usage { return e.usage }
func (e *RejectedResponse) Error() string     { return e.cause.Error() }
func (e *RejectedResponse) Unwrap() error     { return e.cause }

func checkInterruption(ctx context.Context, interrupted func(context.Context) bool) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("model interruption check panic: %v", v)
		}
	}()
	if ctx.Err() == nil && interrupted != nil && interrupted(ctx) {
		return context.Canceled
	}
	return ctx.Err()
}

func (c *pendingCall) retired() bool {
	return (c.billing.run != nil && !c.billing.run.Active()) || (c.available != nil && !c.available())
}

func (c *pendingCall) checkAdmission(ctx context.Context, interrupted func(context.Context) bool) error {
	if c.access == nil && interrupted == nil {
		return c.check(ctx, nil)
	}
	return c.waitGuard(ctx, func() error { return c.check(ctx, interrupted) })
}

func (c *pendingCall) checkTurn(ctx context.Context, interrupted func(context.Context) bool) error {
	if interrupted == nil {
		return c.ctx.Err()
	}
	return c.waitGuard(ctx, func() error { return checkInterruption(c.ctx, interrupted) })
}

// A trusted access or interruption callback may ignore cancellation. It owns
// neither the reservation nor the response; only the waiter may use its verdict.
func (c *pendingCall) waitGuard(ctx context.Context, check func() error) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A canceled guard can outlive both the caller and its reservation.
	// Keep its generation pinned without delaying settlement or receipts.
	var leave func()
	var retired <-chan struct{}
	if run := c.billing.run; run != nil {
		retired = run.Context().Done()
		var ok bool
		leave, ok = run.Enter()
		if !ok {
			return pluginlife.ErrRetired
		}
	}
	done := make(chan error, 1)
	go func() {
		if leave != nil {
			defer leave()
		}
		done <- check()
	}()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		if err := c.ctx.Err(); err != nil {
			return err
		}
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	case <-retired:
		return pluginlife.ErrRetired
	}
}

// The service strips caller values and links its own cancellation. Check both
// lifetimes around the potentially blocking access lookup, including retries.
func (c *pendingCall) check(ctx context.Context, interrupted func(context.Context) bool) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("model admission panic: %v", v)
		}
	}()
	if err := checkInterruption(c.ctx, interrupted); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.retired() {
		return pluginlife.ErrRetired
	}
	if c.access != nil {
		if err := c.access(ctx); err != nil {
			return err
		}
		// An interruption can precede cancellation of the linked context.
		if err := checkInterruption(c.ctx, interrupted); err != nil {
			return err
		}
	} else if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.retired() {
		return pluginlife.ErrRetired
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// ModelAdmission tracks one model invocation. Access checks may run repeatedly.
// Only a verified invocation counts as an iteration or consumes a checkpoint.
type ModelAdmission struct {
	mu              sync.Mutex
	closed, started bool
}

func (a *ModelAdmission) enter(ctx context.Context, confirm bool) error {
	if a == nil {
		return ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.started || ctx.Err() != nil {
		return context.Canceled
	}
	a.started = confirm
	return nil
}

// Close fences late dispatches before the caller decides whether to restore
// its checkpoint. A late success can still settle, but cannot change the claim.
func (a *ModelAdmission) Close() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	return a.started
}

func (c *pendingCall) dispatch(ctx context.Context, settlement *modelservice.Settlement, interrupted func(context.Context) bool, admission *ModelAdmission) (resp *core.ChatResponse, err error) {
	defer recoverProvider(&resp, &err)
	check := func(call context.Context) error {
		if err := c.checkAdmission(call, interrupted); err != nil {
			// A retired selection follows the same settlement path as a failed
			// service lookup, including release before reporting the failure.
			if errors.Is(err, pluginlife.ErrRetired) {
				return err
			}
			return &admissionDenied{err}
		}
		return nil
	}
	confirm := func(live context.Context) error {
		if err := admission.enter(live, true); err != nil {
			return &admissionDenied{err}
		}
		return nil
	}
	// With a snapshot, a native adapter may still be a forwarding wrapper.
	// Authorize it now, but only the service can confirm a forward after
	// validating the route and the request. Without a snapshot no forward
	// is possible, so this is an independent provider.
	_, public := c.provider.(*modelservice.Provider)
	if !public {
		if err := check(ctx); err != nil {
			return nil, err
		}
		if err := admission.enter(ctx, c.available == nil); err != nil {
			return nil, &admissionDenied{err}
		}
	} else if err := c.checkTurn(ctx, interrupted); err != nil {
		return nil, &admissionDenied{err}
	}
	call, finish, err := modelservice.WithChatAdmission(ctx, settlement, check, confirm)
	if err != nil {
		return nil, err
	}
	defer func() {
		forwarded, forwardErr := finish()
		var denied *admissionDenied
		if forwardErr != nil && (err == nil || errors.As(forwardErr, &denied)) {
			resp, err = nil, forwardErr
		}
		if !public && c.available != nil && err == nil && resp != nil && !forwarded {
			// An independent native adapter confirmed execution by returning a reply.
			_ = admission.enter(ctx, true)
		}
	}()
	return c.provider.Chat(call, c.request)
}

// Chat returns model and settlement errors separately. The loop must check
// settlement before dispatching tools. interrupted covers trusted turn guards
// that can expire before ctx observes their cancellation.
func (p PreparedCall) Chat(interrupted func(context.Context) bool) (*core.ChatResponse, error, error) {
	return p.ChatWithAdmission(interrupted, nil)
}

// ChatWithAdmission additionally tracks a single checkpoint claim. Permission
// checks always belong in PrepareWithAccess, including for native adapters.
func (p PreparedCall) ChatWithAdmission(interrupted func(context.Context) bool, admission *ModelAdmission) (*core.ChatResponse, error, error) {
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
	var retired <-chan struct{}
	if c.billing.run != nil {
		retired = c.billing.run.Context().Done()
		if interrupted != nil {
			// A native caller need not link its own context to this run. Use
			// the same turn values, but cancel every interruption callback on
			// retirement, including a check after the worker has returned.
			turn, stop := c.workerContext()
			defer stop()
			guard := interrupted
			interrupted = func(context.Context) bool { return turn.Err() != nil || guard(turn) }
		}
	}
	var settlement modelservice.Settlement
	rejected := func(cause error) error {
		if usage, ok := settlement.Completed(nil, cause); ok {
			return &RejectedResponse{cause: cause, usage: usage}
		}
		return cause
	}
	type result struct {
		response       *core.ChatResponse
		err, commitErr error
	}
	done := make(chan result, 1)
	go func() {
		if c.leave != nil {
			defer c.leave()
		}
		worker, stop := c.workerContext()
		defer stop()
		resp, err := c.dispatch(worker, &settlement, interrupted, admission)
		if err == nil && resp == nil {
			err = errors.New("provider returned no response")
		}
		usage, completed := settlement.Completed(resp, err)
		var denied *admissionDenied
		if !completed && errors.As(err, &denied) {
			// A slow release must not occupy a subagent slot.
			done <- result{err: denied.error}
			if c.state != nil {
				defer c.finishSettlement()
				if c.reservation != "" {
					c.release(billing.ReasonRequestCancelled)
				}
			}
			return
		}
		var commitErr error
		if c.state != nil {
			commitErr = c.settle(worker, usage, completed, err)
			// Receipt ownership ends with settlement. A caller may already be
			// canceled and its successor must not wait on the delivery guard.
			c.finishSettlement()
		}
		if err != nil {
			done <- result{err: rejected(err), commitErr: commitErr}
			return
		}
		// This repeatable guard can block. Keep it in the worker so a canceled
		// caller can leave without authorizing a late result or a second claim.
		if err := c.check(worker, interrupted); err != nil {
			failure := &RejectedResponse{cause: err, usage: usage}
			if calls := resp.Message.ToolCalls; len(calls) > 0 {
				failure.tool, failure.hasTool = calls[0].Function.Name, true
			}
			done <- result{err: failure, commitErr: commitErr}
			return
		}
		done <- result{response: withSettledUsage(resp, usage), commitErr: commitErr}
	}()
	select {
	case value := <-done:
		if err := c.checkTurn(ctx, interrupted); err != nil {
			return nil, rejected(err), value.commitErr
		}
		if value.err == nil && c.retired() {
			return nil, rejected(pluginlife.ErrRetired), value.commitErr
		}
		return value.response, value.err, value.commitErr
	case <-ctx.Done():
		return nil, rejected(ctx.Err()), nil
	case <-retired:
		return nil, rejected(pluginlife.ErrRetired), nil
	}
}

// Keep the original response and usage metadata when the counts match. An
// adapter may rebuild the response or edit its usage after a successful call.
func withSettledUsage(resp *core.ChatResponse, usage core.Usage) *core.ChatResponse {
	var reported core.Usage
	if resp.Usage != nil {
		reported = *resp.Usage
	}
	if reported.PromptTokens == usage.PromptTokens && reported.CompletionTokens == usage.CompletionTokens && reported.TotalTokens == usage.TotalTokens {
		return resp
	}
	result := *resp
	result.Usage = &usage
	return &result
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
