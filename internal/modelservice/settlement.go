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
// request. An ordinary provider need not participate in modelservice.
func (s *Settlement) Completed(resp *core.ChatResponse, err error) (core.Usage, bool) {
	if counts := s.completed.Load(); counts != nil {
		return *counts, true
	}
	if err != nil || resp == nil {
		return core.Usage{}, false
	}
	if resp.Usage == nil {
		return core.Usage{}, true
	}
	return *resp.Usage, true
}
