package modelservice

import (
	"context"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// Settlement belongs to one call of a reservation-owning worker. The service
// may discard a successful response because the caller or a generation ended.
// Only the token counts survive for settlement, never the response, tools,
// caller identity or a callback into billing.
type Settlement struct{ completed atomic.Pointer[core.Usage] }

type settlementKey struct{}

func (s *Settlement) WithContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, settlementKey{}, s)
}

func (s *Settlement) record(usage *core.Usage) {
	if s == nil {
		return
	}
	counts := &core.Usage{}
	if usage != nil {
		counts.PromptTokens = usage.PromptTokens
		counts.CompletionTokens = usage.CompletionTokens
		counts.TotalTokens = usage.TotalTokens
	}
	s.completed.CompareAndSwap(nil, counts)
}

// Completed distinguishes a successful response without usage from a failed
// request. Record a native provider's successful response before settlement I/O
// so an interrupted waiter can still read this call's counts with Completed(nil, err).
func (s *Settlement) Completed(resp *core.ChatResponse, err error) (core.Usage, bool) {
	if err == nil && resp != nil && s.completed.Load() == nil {
		s.record(resp.Usage)
	}
	if counts := s.completed.Load(); counts != nil {
		return *counts, true
	}
	return core.Usage{}, false
}
