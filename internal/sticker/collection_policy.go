package sticker

import (
	"context"
	"sync"
)

// CollectionPolicy is immutable and bound to one published Host registration.
// Commit serializes a short, irreversible mutation with grant retirement. Never
// hold this admission across JS, image downloads, or remote vision requests.
type CollectionPolicy struct {
	Auto            func(context.Context, string) (CollectionDecision, error)
	Commit          func(func() error) error
	ResumeSummaries bool
}

type CollectionDecision struct {
	Collect         bool `json:"collect"`
	IncrementWeight bool `json:"increment"`
	Summarize       bool `json:"summarize"`
}

// The stealer and summary worker share the same publication boundary. A fresh
// generation (also for Go rollback) prevents late work from borrowing authority.
type collectionGate struct {
	mu      sync.RWMutex
	current *collectionGeneration
}

type collectionGeneration struct {
	policy *CollectionPolicy
	ctx    context.Context
	cancel context.CancelFunc
}

func newCollectionGeneration(parent context.Context, policy *CollectionPolicy) *collectionGeneration {
	ctx, cancel := context.WithCancel(parent)
	return &collectionGeneration{policy: policy, ctx: ctx, cancel: cancel}
}

func (g *collectionGate) snapshot() *collectionGeneration {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.current
}

func (gen *collectionGeneration) active() bool {
	return gen.ctx.Err() == nil && (gen.policy == nil || gen.policy.Commit != nil)
}

func (gen *collectionGeneration) resumes() bool {
	return gen.active() && (gen.policy == nil || gen.policy.ResumeSummaries)
}

func (g *collectionGate) commit(gen *collectionGeneration, admission func(func() error) error, fn func() error) error {
	apply := func() error {
		g.mu.RLock()
		defer g.mu.RUnlock()
		if g.current != gen || !gen.active() {
			return context.Canceled
		}
		return fn()
	}
	if gen.policy == nil {
		return apply()
	}
	if !gen.active() {
		return context.Canceled
	}
	if admission == nil {
		admission = gen.policy.Commit
	}
	return admission(apply)
}

// SetPolicy switches the entire observation and summary pipeline. nil is an
// explicit return to Go; a non-nil policy without Commit is disabled.
func (s *Stealer) SetPolicy(policy *CollectionPolicy) {
	s.gate.mu.Lock()
	defer s.gate.mu.Unlock()
	s.setPolicyLocked(policy, true)
}

// PublishPolicy holds observation admission across the host's atomic switch.
// A failed switch leaves observations, pending jobs and the old context intact.
// A replacement cancels old work without replaying an in-flight vision request.
func (s *Stealer) PublishPolicy(previous, next *CollectionPolicy, publish func() error) error {
	s.gate.mu.Lock()
	defer s.gate.mu.Unlock()
	current := s.gate.current
	if previous == nil && current.active() || previous != nil && (current.policy != previous || !current.active()) {
		return context.Canceled
	}
	if err := publish(); err != nil {
		return err
	}
	s.setPolicyLocked(next, previous == nil)
	return nil
}

func (s *Stealer) setPolicyLocked(policy *CollectionPolicy, resume bool) {
	s.gate.current.cancel()
	s.gate.current = newCollectionGeneration(s.Context(), policy)
	s.clearObservedScope("")
	if worker := s.summarizer; worker != nil {
		// The worker may already have dequeued an old job. It also checks the
		// generation before provider admission and again at result commit.
		for len(worker.queue) > 0 {
			select {
			case <-worker.queue:
			default:
			}
		}
		if resume && worker.started {
			worker.enqueueUnsummarizedLocked()
		}
	}
}
