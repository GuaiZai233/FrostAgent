package observation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/google/uuid"
)

const (
	queueSize        = 64
	maxSubscriptions = 64
)

// Logger is the only log capability used by the worker. It has no log read,
// persistence configuration or access to session images.
type Logger interface {
	Warn(logs.Category, string, ...string)
}

// Bus belongs to exactly one assembly. Constructing it and registering staged
// observers starts no work. The scope owns all workers and the final join.
type Bus struct {
	goWorker             func(func()) bool
	log                  Logger
	ctx                  context.Context
	instance, generation string
	mu                   sync.Mutex
	started, closed      bool
	sequence             uint64
	subs                 map[*subscription]struct{}
	workers              int // includes retiring subscriptions still in their callback
}

func New(scope *runtimescope.Scope) *Bus {
	return &Bus{
		goWorker: scope.Go, log: scope.Log(), ctx: scope.Lifetime(),
		instance: scope.InstanceID(), generation: uuid.NewString(), subs: make(map[*subscription]struct{}),
	}
}

// Feed is bound to the declaring module by the builder. It cannot publish,
// close the bus or revoke another subscriber by name.
type Feed struct {
	bus   *Bus
	owner string
}

func (b *Bus) ForOwner(owner string) Feed { return Feed{b, owner} }

type Handler func(context.Context, Event) error

type delivery struct {
	sequence uint64
	event    Event
}

type subscription struct {
	run     *pluginlife.Run
	feed    Feed
	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan delivery
	handle  Handler
	dropped atomic.Uint64
}

type Handle struct{ sub *subscription }

func (h Handle) Dropped() uint64 { return h.sub.dropped.Load() }

func (f Feed) Subscribe(fn Handler) (Handle, error) { return f.subscribe(nil, fn) }

// SubscribePlugin binds both queued deliveries and the current callback to
// the exact generation. Observer contexts still contain no host credentials.
func (b *Bus) SubscribePlugin(run *pluginlife.Run, fn Handler) error {
	if run == nil || fn == nil {
		return errors.New("invalid plugin observer")
	}
	h, err := b.ForOwner(run.ID()).subscribe(run, func(ctx context.Context, event Event) error {
		done, ok := run.Enter()
		if !ok {
			return nil
		}
		defer done()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(run.Context(), cancel)()
		if !run.Active() {
			return nil
		}
		return fn(ctx, event)
	})
	if err != nil {
		return err
	}
	if err := run.Own(func() error { h.Dispose(); return nil }); err != nil {
		h.Dispose()
		return err
	}
	return nil
}

func (f Feed) subscribe(run *pluginlife.Run, fn Handler) (Handle, error) {
	b := f.bus
	if b == nil || strings.TrimSpace(f.owner) == "" || fn == nil {
		return Handle{}, errors.New("invalid observer")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ctx.Err() != nil {
		return Handle{}, context.Canceled
	}
	if max(len(b.subs), b.workers) >= maxSubscriptions {
		return Handle{}, errors.New("observer limit reached")
	}
	// Scope.Context carries instance settings and credentials. Give observers
	// only independent cancellation, never the scope or a request ancestor.
	ctx, cancel := context.WithCancel(b.ctx)
	s := &subscription{feed: f, run: run, ctx: ctx, cancel: cancel, queue: make(chan delivery, queueSize), handle: fn}
	if b.started && !b.launch(s) {
		cancel()
		return Handle{}, context.Canceled
	}
	b.subs[s] = struct{}{}
	return Handle{s}, nil
}

// Dispose cancels an admitted callback and discards queued work. Never join a
// worker here: callbacks may revoke themselves or register another observer.
func (h Handle) Dispose() {
	if s := h.sub; s != nil {
		b := s.feed.bus
		b.mu.Lock()
		delete(b.subs, s)
		s.cancel()
		b.mu.Unlock()
	}
}

func (b *Bus) Start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.started || b.ctx.Err() != nil {
		return
	}
	b.started = true
	for s := range b.subs {
		if !b.launch(s) {
			return // scope cancellation raced activation
		}
	}
}

func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for s := range b.subs {
		s.cancel()
	}
	clear(b.subs)
}

// Called with the admission lock held. Never hold the lock over user code,
// logger I/O or a wait for a worker.
func (b *Bus) launch(s *subscription) bool {
	if !b.goWorker(func() {
		defer func() {
			b.mu.Lock()
			b.workers--
			delete(b.subs, s)
			b.mu.Unlock()
		}()
		defer s.cancel()
		s.listen()
	}) {
		return false
	}
	b.workers++
	return true
}

func (s *subscription) listen() {
	b := s.feed.bus
	var consumed, reported uint64
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-s.ctx.Done():
			return
		case item := <-s.queue:
			// The queue can be ready simultaneously with cancellation. This
			// check is admission, not a promise to preempt in-flight Go code.
			if s.ctx.Err() != nil || b.ctx.Err() != nil {
				return
			}
			if item.sequence <= consumed {
				continue
			}
			consumed = item.sequence // even errors and panics are not retried
			if fault := notify(s.ctx, s.handle, item.event); fault != "" {
				b.log.Warn(logs.SYSTEM, fmt.Sprintf("observer %s: %s (%s)", s.feed.owner, fault, item.event.Type))
			}
			if n := s.dropped.Load(); n != reported {
				b.log.Warn(logs.SYSTEM, fmt.Sprintf("observer %s: queue full, dropped %d events", s.feed.owner, n-reported))
				reported = n
			}
		}
	}
}

// Never stringify errors or recovered values: even Error/String may panic or
// include secrets. Only the host-selected fault class reaches instance logs.
func notify(ctx context.Context, fn Handler, event Event) (fault string) {
	defer func() {
		if recover() != nil {
			fault = "panic"
		}
	}()
	if fn(ctx, event) != nil {
		return "error"
	}
	return ""
}
