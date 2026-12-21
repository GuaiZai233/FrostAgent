// Package events provides the instance-scoped generic event and middleware
// core. Business event names, payloads and contracts belong to service plugins.
package events

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// Logger is the only log capability used here. Event payloads, handler errors
// and recovered panic values never reach the log.
type Logger interface {
	Warn(logs.Category, string, ...string)
}

type Mode string

const (
	ModeEmit      Mode = "emit"
	ModeParallel  Mode = "parallel"
	ModeSerial    Mode = "serial"
	ModeBail      Mode = "bail"
	ModeWaterfall Mode = "waterfall"
)

var (
	ErrInvalid         = errors.New("invalid event subscription")
	ErrListenerPanic   = errors.New("event listener panic")
	ErrNextUnavailable = errors.New("event middleware next unavailable")
	ErrNextRepeated    = errors.New("event middleware next already called")
	ErrDispatchDone    = errors.New("event dispatch finished")

	errStale      = errors.New("event subscription no longer active")
	errStaleAfter = errors.New("event subscription revoked during callback")
)

// Handler is an in-process listener. Language adapters own wire conversion.
type Handler func(context.Context, *Call) (any, error)

// callControl is shared by every copy of a Call so a retained or copied
// handle cannot repeat Next or outlive its dispatch state.
type callControl struct {
	nexted atomic.Bool
	done   atomic.Bool
}

// Call is one listener invocation. Args is a private deep copy; serial and
// bail listeners ignore Next, while waterfall listeners can continue once.
type Call struct {
	Name string
	Mode Mode
	Args []any

	origin  context.Context
	sources []context.Context
	root    context.Context
	ctx     context.Context
	sub     *subscription
	next    func(context.Context, []any) (any, error)
	chain   *chainControl
	control *callControl
}

// Next continues a waterfall chain. Calling it without arguments forwards the
// current Args (including mutations made before the call); passing arguments
// replaces them for downstream listeners. A retained or repeated Next never
// replays downstream listeners. The explicit context contributes cancellation
// and deadline only; it can never detach downstream work from the upstream
// listener's revocation.
func (c *Call) Next(ctx context.Context, args ...any) (any, error) {
	if c == nil || c.next == nil {
		return nil, ErrNextUnavailable
	}
	control := c.control
	if control == nil {
		control = &callControl{}
	}
	if !control.nexted.CompareAndSwap(false, true) {
		return nil, ErrNextRepeated
	}
	if control.done.Load() {
		return nil, ErrDispatchDone
	}
	if c.sub != nil && c.sub.disposed.Load() {
		return nil, ErrDispatchDone
	}
	if c.sub != nil && c.sub.run != nil && !c.sub.run.Active() {
		return nil, ErrDispatchDone
	}
	if c.chain != nil && !c.chain.begin() {
		return nil, ErrDispatchDone
	}
	if c.chain != nil {
		defer c.chain.end()
	}
	if ctx == nil {
		ctx = c.ctx
	}
	if ctx == nil {
		ctx = c.root
	}
	// The detached contexts below propagate cancellation asynchronously.
	// Check every direct source synchronously so a callback that cancels and
	// calls Next in the same turn cannot start downstream work. Explicit
	// contexts from every hop stay in the dispatch's source chain; they never
	// pass values to listeners and are discarded when the dispatch finishes.
	if err := firstEventContextError(ctx); err != nil {
		return nil, err
	}
	for _, base := range c.sources {
		if err := firstEventContextError(base); err != nil {
			return nil, err
		}
	}
	if c.chain != nil {
		source := c.chain.addSource(ctx)
		defer c.chain.removeSource(source)
		if err := c.chain.contextError(); err != nil {
			return nil, err
		}
	}
	var nextArgs []any
	var err error
	if len(args) > 0 {
		nextArgs, err = cloneArgs(args)
	} else {
		nextArgs, err = cloneArgs(c.Args)
	}
	if err != nil {
		return nil, err
	}
	nextCtx, cancelNext := detachedContext(ctx, c.ctx, c.origin, c.root)
	defer cancelNext()
	return c.next(nextCtx, nextArgs)
}

func firstEventContextError(contexts ...context.Context) error {
	for _, ctx := range contexts {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

type subscription struct {
	hub       *Hub
	owner     string
	name      string
	run       *pluginlife.Run
	listener  Handler
	ctx       context.Context
	cancel    context.CancelFunc
	disposed  atomic.Bool
	stopWatch func() bool // hub.mu
}

// Handle is a single explicit subscription. Dispose is idempotent and does
// not wait for an in-flight callback; cleanup barriers belong to run pins,
// the scope wait group and the dispatch itself.
type Handle struct{ sub *subscription }

func (h Handle) Active() bool { return h.sub != nil && !h.sub.disposed.Load() }

func (h Handle) Dispose() {
	s := h.sub
	if s == nil || s.hub == nil {
		return
	}
	b := s.hub
	var becameDisposed bool
	var stopWatch func() bool
	b.mu.Lock()
	if !s.disposed.Swap(true) {
		becameDisposed = true
		stopWatch = s.stopWatch
		s.stopWatch = nil
		if list := b.subs[s.name]; list != nil {
			filtered := list[:0]
			for _, current := range list {
				if current != s {
					filtered = append(filtered, current)
				}
			}
			if len(filtered) == 0 {
				delete(b.subs, s.name)
			} else {
				b.subs[s.name] = filtered
			}
		}
	}
	b.mu.Unlock()
	if becameDisposed {
		if stopWatch != nil {
			stopWatch()
		}
		s.cancel()
	}
}

// Hub belongs to one instance assembly. Constructing it and registering
// listeners starts no work. Start admits dispatch after runtime publication;
// Close revokes subscriptions and cancels their callback contexts.
type Hub struct {
	goWorker  func(func()) bool
	log       Logger
	ctx       context.Context
	mu        sync.Mutex
	started   bool
	closed    bool
	lifecycle *pluginlife.Manager
	stopScope func() bool // hub.mu
	subs      map[string][]*subscription
	active    int
	waitCh    chan struct{}
}

func New(scope *runtimescope.Scope) *Hub {
	b := &Hub{
		goWorker: scope.Go,
		log:      scope.Log(),
		ctx:      scope.Lifetime(),
		subs:     make(map[string][]*subscription),
	}
	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.closed = true
	} else {
		b.stopScope = context.AfterFunc(b.ctx, b.Close)
	}
	b.mu.Unlock()
	return b
}

func validEventName(name string) bool {
	if name == "" || len(name) > 256 || strings.TrimSpace(name) == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validOwner(owner string) bool {
	return owner != "" && strings.TrimSpace(owner) != ""
}

// Subscribe registers a host/module-owned listener. Ordinary registration
// appends; prepend inserts each new listener at the head of the queue.
func (b *Hub) Subscribe(owner, name string, listener Handler, prepend bool) (Handle, error) {
	if b == nil || !validOwner(owner) || !validEventName(name) || listener == nil {
		return Handle{}, ErrInvalid
	}
	return b.subscribe(owner, name, listener, prepend, nil)
}

// BindLifecycle binds this hub to the one lifecycle manager whose runs may
// subscribe through SubscribeRun. It is called once during assembly before any
// module activation; a hub cannot be rebound to another instance manager.
func (b *Hub) BindLifecycle(m *pluginlife.Manager) error {
	if b == nil || m == nil {
		return ErrInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lifecycle != nil {
		if b.lifecycle == m {
			return nil
		}
		return pluginlife.ErrConflict
	}
	b.lifecycle = m
	return nil
}

// SubscribeRun binds a listener to an exact plugin generation owned by this
// hub's bound lifecycle manager. During activation it is registered through
// Run.Own; an active, already sealed run is also supported and watched until
// its generation context ends. Unpublished, held, failed and cross-instance
// generations remain invisible until they become active.
func (b *Hub) SubscribeRun(run *pluginlife.Run, name string, listener Handler, prepend bool) (Handle, error) {
	if b == nil || run == nil || run.ID() == "" || !validEventName(name) || listener == nil {
		return Handle{}, ErrInvalid
	}
	if run.Context().Err() != nil {
		return Handle{}, errors.Join(pluginlife.ErrRetired, context.Canceled)
	}
	h, err := b.subscribe(run.ID(), name, listener, prepend, run)
	if err != nil {
		return Handle{}, err
	}
	if err := run.Own(func() error { h.Dispose(); return nil }); err != nil {
		if !run.Active() {
			h.Dispose()
			return Handle{}, errors.Join(pluginlife.ErrConflict, err)
		}
		// A dynamic subscription on an already active generation cannot add a
		// Run.Own disposer. Its generation context still revokes it.
		stop := context.AfterFunc(run.Context(), h.Dispose)
		b.mu.Lock()
		if h.sub.disposed.Load() {
			b.mu.Unlock()
			stop()
		} else {
			h.sub.stopWatch = stop
			b.mu.Unlock()
		}
		if run.Context().Err() != nil {
			h.Dispose()
			return Handle{}, errors.Join(pluginlife.ErrRetired, context.Canceled)
		}
	}
	return h, nil
}

func (b *Hub) subscribe(owner, name string, listener Handler, prepend bool, run *pluginlife.Run) (Handle, error) {
	ctx, cancel := context.WithCancel(b.ctx)
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		cancel()
		return Handle{}, context.Canceled
	}
	if run != nil && (b.lifecycle == nil || !b.lifecycle.OwnsRun(run)) {
		b.mu.Unlock()
		cancel()
		return Handle{}, pluginlife.ErrConflict
	}
	s := &subscription{
		hub: b, owner: owner, name: name, run: run, listener: listener,
		ctx: ctx, cancel: cancel,
	}
	if prepend {
		b.subs[name] = append([]*subscription{s}, b.subs[name]...)
	} else {
		b.subs[name] = append(b.subs[name], s)
	}
	b.mu.Unlock()
	return Handle{sub: s}, nil
}

// beginCallback counts one in-flight listener invocation. Close prevents new
// callbacks from starting, while callbacks already admitted finish normally.
func (b *Hub) beginCallback() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ctx.Err() != nil {
		return false
	}
	b.active++
	return true
}

func (b *Hub) endCallback() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.active > 0 {
		b.active--
	}
	if b.active == 0 && b.waitCh != nil {
		close(b.waitCh)
		b.waitCh = nil
	}
	b.mu.Unlock()
}

// Wait blocks until every callback admitted before Close has returned. Close
// itself remains nonblocking and safe to call from a listener; assemblies call
// Wait before releasing resources that listeners may still use.
func (b *Hub) Wait() {
	if b == nil {
		return
	}
	b.mu.Lock()
	for b.active > 0 {
		if b.waitCh == nil {
			b.waitCh = make(chan struct{})
		}
		ch := b.waitCh
		b.mu.Unlock()
		<-ch
		b.mu.Lock()
	}
	b.mu.Unlock()
}

func (b *Hub) Start() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.started || b.ctx.Err() != nil {
		return
	}
	b.started = true
}

func (b *Hub) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	stopScope := b.stopScope
	b.stopScope = nil
	var cancels []context.CancelFunc
	var stops []func() bool
	for name, list := range b.subs {
		for _, s := range list {
			if !s.disposed.Swap(true) {
				cancels = append(cancels, s.cancel)
				if s.stopWatch != nil {
					stops = append(stops, s.stopWatch)
					s.stopWatch = nil
				}
			}
		}
		delete(b.subs, name)
	}
	b.mu.Unlock()
	if stopScope != nil {
		stopScope()
	}
	for _, stop := range stops {
		stop()
	}
	for _, cancel := range cancels {
		cancel()
	}
}

func (b *Hub) snapshot(name string) ([]*subscription, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started || b.closed || b.ctx.Err() != nil {
		return nil, false
	}
	list := b.subs[name]
	if len(list) == 0 {
		return nil, true
	}
	out := make([]*subscription, 0, len(list))
	for _, s := range list {
		if s.disposed.Load() {
			continue
		}
		if s.run != nil && !s.run.Active() {
			continue
		}
		out = append(out, s)
	}
	return out, true
}

func (s *subscription) pin() (func(), bool) {
	if s == nil || s.disposed.Load() {
		return nil, false
	}
	if s.run == nil {
		return func() {}, true
	}
	if !s.run.Active() {
		return nil, false
	}
	done, ok := s.run.Enter()
	if !ok || s.disposed.Load() {
		if ok {
			done()
		}
		return nil, false
	}
	return done, true
}

// invoke executes one listener without holding the hub or lifecycle graph
// lock. origin, root and parent contribute cancellation and deadline only; all
// context values are discarded before crossing into listener code.
func (s *subscription) invoke(origin, root, parent context.Context, name string, mode Mode, args []any, next func(context.Context, []any) (any, error), chain *chainControl) (value any, err error) {
	if s == nil || s.hub == nil {
		return nil, errStale
	}
	if s.disposed.Load() {
		return nil, errStale
	}
	if !s.hub.beginCallback() {
		return nil, errStale
	}
	defer s.hub.endCallback()
	run := s.run
	var runCtx context.Context
	if run != nil {
		if !run.Active() {
			return nil, errStale
		}
		done, ok := run.Enter()
		if !ok {
			return nil, errStale
		}
		defer done()
		runCtx = run.Context()
		if !run.Active() || s.disposed.Load() {
			return nil, errStale
		}
	}
	ctx, cancel := detachedContext(parent, root, s.hub.ctx, s.ctx, runCtx)
	defer cancel()
	sources := []context.Context{origin, root, parent, s.hub.ctx, s.ctx, runCtx}
	if s.disposed.Load() || (run != nil && !run.Active()) {
		return nil, errStale
	}
	if err := firstEventContextError(sources...); err != nil {
		if s.disposed.Load() || (run != nil && !run.Active()) {
			return nil, errStale
		}
		return nil, err
	}
	if chain != nil {
		if err := chain.contextError(); err != nil {
			if s.disposed.Load() || (run != nil && !run.Active()) {
				return nil, errStale
			}
			return nil, err
		}
	}
	callArgs, err := cloneArgs(args)
	if err != nil {
		return nil, err
	}
	call := &Call{
		Name: name, Mode: mode, Args: callArgs,
		origin: origin, sources: sources, root: root, ctx: ctx, sub: s, next: next, chain: chain,
		control: &callControl{},
	}
	ran := false
	defer func() {
		call.control.done.Store(true)
		recovered := recover()
		if recovered != nil {
			value, err = nil, ErrListenerPanic
			s.hub.logFault(s.owner, name, "panic")
			return
		}
		if ran && (s.disposed.Load() || (run != nil && !run.Active())) {
			value, err = nil, errStaleAfter
			return
		}
		if s.disposed.Load() || (run != nil && !run.Active()) {
			value, err = nil, errStale
			return
		}
		if contextErr := firstEventContextError(sources...); contextErr != nil {
			value, err = nil, contextErr
			return
		}
		if chain != nil {
			if contextErr := chain.contextError(); contextErr != nil {
				value, err = nil, contextErr
				return
			}
		}
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, ErrListenerPanic) && !errors.Is(err, errStale) && !errors.Is(err, errStaleAfter) && !errors.Is(err, ErrPayload) {
				s.hub.logFault(s.owner, name, "error")
			}
			return
		}
		if ctx.Err() != nil {
			value, err = nil, ctx.Err()
		}
	}()
	ran = true
	value, err = s.listener(ctx, call)
	return value, err
}
func (b *Hub) logFault(owner, name, fault string) {
	if b == nil || b.log == nil {
		return
	}
	b.log.Warn(logs.SYSTEM, fmt.Sprintf("event listener %s: %s (%s)", owner, fault, name))
}

// Emit broadcasts a notification without waiting for listener completion.
// Every observer runs in its own scope-tracked task so slow, failing or
// panicking listeners cannot block or corrupt other plugins.
func (b *Hub) Emit(ctx context.Context, name string, args ...any) {
	if b == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	subs, ok := b.snapshot(name)
	if !ok || len(subs) == 0 {
		return
	}
	argsCopy, err := cloneArgs(args)
	if err != nil {
		return
	}
	for _, s := range subs {
		if s.disposed.Load() || (s.run != nil && !s.run.Active()) {
			continue
		}
		// Pin the generation before leaving the caller so teardown cannot
		// complete between snapshot and goroutine scheduling.
		pin, live := s.pin()
		if !live {
			continue
		}
		if !b.goWorker(func() {
			defer pin()
			_, _ = s.invoke(ctx, ctx, ctx, name, ModeEmit, argsCopy, nil, nil)
		}) {
			pin()
			break
		}
	}
}

// Parallel invokes all listeners concurrently and waits for all of them.
// Results follow registration order; failures are joined and isolated.
func (b *Hub) Parallel(ctx context.Context, name string, args ...any) ([]any, error) {
	if b == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	subs, ok := b.snapshot(name)
	if !ok || len(subs) == 0 {
		return nil, nil
	}
	argsCopy, err := cloneArgs(args)
	if err != nil {
		return nil, err
	}
	results := make([]any, len(subs))
	errs := make([]error, len(subs))
	var launchErr error
	var wg sync.WaitGroup
	for i, s := range subs {
		if s.disposed.Load() || (s.run != nil && !s.run.Active()) {
			continue
		}
		wg.Add(1)
		if !b.goWorker(func() {
			defer wg.Done()
			value, err := s.invoke(ctx, ctx, ctx, name, ModeParallel, argsCopy, nil, nil)
			if errors.Is(err, errStale) || errors.Is(err, errStaleAfter) {
				return
			}
			results[i] = value
			errs[i] = err
		}) {
			wg.Done()
			launchErr = context.Canceled
			break
		}
	}
	wg.Wait()
	var combined []error
	if launchErr != nil {
		combined = append(combined, launchErr)
	}
	for _, err := range errs {
		if err != nil {
			combined = append(combined, err)
		}
	}
	if err := ctx.Err(); err != nil {
		combined = append(combined, err)
	}
	return results, errors.Join(combined...)
}

// Serial invokes listeners sequentially and stops at the first valid result
// (non-nil and not false). Bail shares the sequential short-circuit semantics
// on Go's synchronous listener contract; Call.Mode distinguishes them for
// language adapters that await or skip asynchronous listener completion.
func (b *Hub) Serial(ctx context.Context, name string, args ...any) (any, error) {
	return b.sequence(ctx, ModeSerial, name, args)
}

func (b *Hub) Bail(ctx context.Context, name string, args ...any) (any, error) {
	return b.sequence(ctx, ModeBail, name, args)
}

func validResult(value any) bool {
	if value == nil {
		return false
	}
	if result, ok := value.(bool); ok && !result {
		return false
	}
	return true
}

func (b *Hub) sequence(ctx context.Context, mode Mode, name string, args []any) (any, error) {
	if b == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	subs, ok := b.snapshot(name)
	if !ok || len(subs) == 0 {
		return nil, nil
	}
	argsCopy, err := cloneArgs(args)
	if err != nil {
		return nil, err
	}
	for _, s := range subs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := s.invoke(ctx, ctx, ctx, name, mode, argsCopy, nil, nil)
		if errors.Is(err, errStale) || errors.Is(err, errStaleAfter) {
			continue
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		if validResult(value) {
			return value, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

type chainSource struct {
	ctx context.Context // chainControl.mu; nil once its Next call returned
}

type chainControl struct {
	mu       sync.Mutex
	finished bool
	inFlight int
	wait     chan struct{}
	sources  []*chainSource // active Next contexts; cleared at finish
}

func (c *chainControl) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return false
	}
	c.inFlight++
	return true
}

func (c *chainControl) end() {
	c.mu.Lock()
	c.inFlight--
	if c.finished && c.inFlight == 0 && c.wait != nil {
		close(c.wait)
		c.wait = nil
	}
	c.mu.Unlock()
}

func (c *chainControl) addSource(ctx context.Context) *chainSource {
	if c == nil {
		return nil
	}
	source := &chainSource{ctx: ctx}
	c.mu.Lock()
	if !c.finished {
		c.sources = append(c.sources, source)
	}
	c.mu.Unlock()
	return source
}

func (c *chainControl) removeSource(source *chainSource) {
	if c == nil || source == nil {
		return
	}
	c.mu.Lock()
	source.ctx = nil
	c.mu.Unlock()
}

func (c *chainControl) contextError() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, source := range c.sources {
		if source == nil || source.ctx == nil {
			continue
		}
		if err := source.ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (c *chainControl) finish() {
	c.mu.Lock()
	c.finished = true
	if c.inFlight == 0 {
		c.sources = nil
		c.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	c.wait = ch
	c.mu.Unlock()
	<-ch
	c.mu.Lock()
	c.sources = nil
	c.mu.Unlock()
}

// Waterfall executes nested middleware through Next. The innermost default
// returns the first argument (or nil), so untouched payloads flow through.
func (b *Hub) Waterfall(ctx context.Context, name string, args ...any) (any, error) {
	if b == nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	subs, ok := b.snapshot(name)
	if !ok {
		return nil, nil
	}
	origin := ctx
	root, cancelRoot := detachedContext(ctx, b.ctx)
	defer cancelRoot()
	argsCopy, err := cloneArgs(args)
	if err != nil {
		return nil, err
	}
	chain := &chainControl{}
	var runAt func(index int, nextCtx context.Context, current []any) (any, error)
	runAt = func(index int, nextCtx context.Context, current []any) (any, error) {
		if err := firstEventContextError(origin, b.ctx, root); err != nil {
			return nil, err
		}
		if err := chain.contextError(); err != nil {
			return nil, err
		}
		for index < len(subs) {
			sub := subs[index]
			index++
			if sub.disposed.Load() || (sub.run != nil && !sub.run.Active()) {
				continue
			}
			nextIndex := index
			next := func(callCtx context.Context, nextArgs []any) (any, error) {
				return runAt(nextIndex, callCtx, nextArgs)
			}
			value, err := sub.invoke(origin, root, nextCtx, name, ModeWaterfall, current, next, chain)
			if errors.Is(err, errStale) {
				continue
			}
			if errors.Is(err, errStaleAfter) {
				return nil, nil
			}
			return value, err
		}
		if len(current) > 0 {
			return current[0], nil
		}
		return nil, nil
	}
	value, err := runAt(0, root, argsCopy)
	chain.finish()
	if contextErr := firstEventContextError(origin, b.ctx, root); contextErr != nil {
		value, err = nil, contextErr
	}
	return value, err
}

// detachedContext preserves cancellation and deadlines from parent and linked
// contexts without carrying any host context value into plugin callbacks. Only
// the internal non-authorizing anti-recursion marker chain is explicitly
// preserved from parent and linked sources.
func detachedContext(parent context.Context, linked ...context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	var earliest time.Time
	hasDeadline := false
	consider := func(ctx context.Context) {
		if ctx == nil {
			return
		}
		if deadline, ok := ctx.Deadline(); ok && (!hasDeadline || deadline.Before(earliest)) {
			earliest, hasDeadline = deadline, true
		}
	}
	consider(parent)
	for _, ctx := range linked {
		consider(ctx)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if hasDeadline {
		ctx, cancel = context.WithDeadline(context.Background(), earliest)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	stops := make([]func() bool, 0, len(linked)+1)
	link := func(base context.Context) {
		if base == nil || base.Done() == nil {
			return
		}
		stops = append(stops, context.AfterFunc(base, func() {
			// A source deadline is represented by this context's own timer so
			// callers observe context.DeadlineExceeded instead of racing with
			// a linked AfterFunc that would cancel it as context.Canceled.
			if base.Err() == context.DeadlineExceeded && hasDeadline {
				return
			}
			cancel()
		}))
	}
	link(parent)
	for _, base := range linked {
		link(base)
	}
	if parent.Err() != nil {
		cancel()
	}
	for _, base := range linked {
		if base != nil && base.Err() != nil {
			cancel()
			break
		}
	}
	markerSources := make([]context.Context, 0, len(linked)+1)
	markerSources = append(markerSources, parent)
	markerSources = append(markerSources, linked...)
	ctx = pluginlife.CarryCallPathMarkers(ctx, markerSources...)
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}
