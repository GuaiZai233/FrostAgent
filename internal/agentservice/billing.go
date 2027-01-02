package agentservice

import (
	"context"
	"fmt"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// Billing belongs to the trusted caller. No provider or guest supplies the
// payer, prices, reservation ID or settlement result.
type Billing struct {
	client *billing.Client
	config billing.Config
	log    *logs.Store
	run    *pluginlife.Run
}

func NewBilling(client *billing.Client, config billing.Config, log *logs.Store) Billing {
	if log == nil {
		log = logs.General
	}
	return Billing{client: client, config: config, log: log}
}

// TrackWorkers keeps a plugin generation alive until its model and settlement
// workers finish. Retiring the run cancels outstanding model work.
func (b Billing) TrackWorkers(run *pluginlife.Run) Billing {
	b.run = run
	return b
}

// BillingRunState tracks request-level billing context and accumulates consumption across tool loop iterations.
type BillingRunState struct {
	mu               sync.Mutex
	nextCall         uint64
	pending          map[*pendingCall]struct{}
	idle             chan struct{}
	usage            core.Usage
	Platform         string `json:"-"`
	ExternalID       string `json:"-"`
	DisplayName      string `json:"-"`
	TaskID           string `json:"-"`
	WelcomeGranted   bool   `json:"-"`
	TotalBilledMinor int64  `json:"-"`
	LastBalanceMinor int64  `json:"-"`
	BillingActive    bool   `json:"-"`
	IterationsBilled int    `json:"-"`
}

func (b *BillingRunState) NextCall() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextCall
	b.nextCall++
	return id
}

func (b *BillingRunState) setBalance(balance int64, welcome bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.LastBalanceMinor = balance
	b.WelcomeGranted = b.WelcomeGranted || welcome
}

// Only a refusal can require waiting for superseded calls. Capture those
// calls at registration so a retry never waits on itself or a newer turn.
func (b *BillingRunState) beginCall(c *pendingCall) []*pendingCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		b.idle = make(chan struct{})
		b.pending = make(map[*pendingCall]struct{})
	}
	prior := b.interruptedCallsLocked()
	c.finished = make(chan struct{})
	b.pending[c] = struct{}{}
	return prior
}

func (b *BillingRunState) interruptedCallsLocked() []*pendingCall {
	var prior []*pendingCall
	for old := range b.pending {
		if old.ctx.Err() != nil {
			prior = append(prior, old)
		}
	}
	return prior
}

// BalanceRetry captures interrupted calls before the first balance lookup so
// a concurrent release cannot be missed. Only invoke it on an explicit refusal.
func (b *BillingRunState) BalanceRetry(platform, externalID string) func(context.Context) bool {
	var prior []*pendingCall
	if b != nil && b.BillingActive && b.Platform == platform && b.ExternalID == externalID {
		b.mu.Lock()
		prior = b.interruptedCallsLocked()
		b.mu.Unlock()
	}
	return func(ctx context.Context) bool { return waitForHolds(ctx, prior) }
}

func waitForHolds(ctx context.Context, prior []*pendingCall) bool {
	closed := false
	for _, old := range prior {
		select {
		case <-old.finished:
			closed = closed || old.holdClosed
		case <-ctx.Done():
			return false
		}
	}
	return closed && ctx.Err() == nil
}

func (c *pendingCall) endCall() {
	if c.leave != nil {
		defer c.leave()
	}
	if c.state != nil {
		c.finishSettlement()
	}
}

// A receipt waits for money and usage, not for the final access check. The
// plugin generation still owns that worker until its callback returns.
func (c *pendingCall) finishSettlement() {
	b := c.state
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, c)
	close(c.finished)
	if len(b.pending) == 0 {
		close(b.idle)
	}
}

// Wait delays only terminal receipt ownership, not processing injected input.
// An interrupted owner leaves all unsettled usage to its successor.
func (b *BillingRunState) Wait(ctx context.Context) bool {
	b.mu.Lock()
	idle, pending := b.idle, len(b.pending)
	b.mu.Unlock()
	if pending == 0 {
		return ctx.Err() == nil
	}
	select {
	case <-idle:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (b *BillingRunState) Usage() core.Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usage
}

// Refresh only after every overlapping reservation has settled. Individual
// commit/release responses can arrive out of order and carry stale balances.
func (b Billing) Wait(ctx context.Context, state *BillingRunState) bool {
	if state == nil || !state.Wait(ctx) {
		return false
	}
	if b.client != nil {
		balanceCtx, cancel := context.WithTimeout(ctx, b.config.Timeout)
		balance, err := b.client.Balance(balanceCtx, state.Platform, state.ExternalID)
		cancel()
		if err == nil && balance != nil && ctx.Err() == nil {
			state.setBalance(balance.BalanceMinor, false)
		} else if err != nil && ctx.Err() == nil {
			b.log.Warn(logs.SYSTEM, fmt.Sprintf("结算后余额刷新失败: %v", err))
		}
	}
	return ctx.Err() == nil
}

type BillingReceipt struct {
	TotalBilledMinor int64
	LastBalanceMinor int64
	WelcomeGranted   bool
	IterationsBilled int
}

func (b *BillingRunState) Receipt() BillingReceipt {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BillingReceipt{b.TotalBilledMinor, b.LastBalanceMinor, b.WelcomeGranted, b.IterationsBilled}
}

// UnreportedReceipt formats the settled usage of state once its pending
// charges finish, or "" when nothing was billed. Runs that own no SessionTurn,
// such as temporary conversations, use it as their early-exit fallback.
func (b Billing) UnreportedReceipt(ctx context.Context, state *BillingRunState) string {
	if state == nil || !state.BillingActive || !b.Wait(ctx, state) {
		return ""
	}
	receipt, usage := state.Receipt(), state.Usage()
	if receipt.IterationsBilled == 0 && !receipt.WelcomeGranted && usage.TotalTokens == 0 {
		return ""
	}
	return billing.FormatReceipt(receipt.TotalBilledMinor, usage.PromptTokens, usage.CompletionTokens, receipt.LastBalanceMinor, receipt.WelcomeGranted)
}
