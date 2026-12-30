package pluginlife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Handler is an in-process binding, not a wire protocol. An adapter owns any
// conversion at the language boundary. Native callers pass their values directly.
type Handler func(context.Context, any) (any, error)

type Service struct {
	provider, consumer *Run
	call               Handler            // legacy private Key export
	operations         map[string]Handler // immutable public service operations
}

// Available is the dependency probe used while a generation is activating. It
// reports whether the provider is live and the consumer is not retired; it is
// not authority to execute an operation (see callable).
func (s Service) Available() bool {
	return s.provider != nil && s.provider.Active() && (s.consumer == nil || s.consumer.ctx.Err() == nil)
}

// MatchesCall checks whether a native handle belongs to this provider run and
// the caller of the current operation. IDs and generation counters alone may
// repeat across managers. This is not a liveness check or a grant to execute.
func (s Service) MatchesCall(ctx context.Context, provider *Run) bool {
	caller, ok := ServiceCallerFromContext(ctx)
	return ok && provider != nil && s.provider == provider && s.consumer != nil &&
		caller.ConsumerID == s.consumer.ID() && caller.ConsumerGeneration == s.consumer.Generation &&
		caller.ProviderID == provider.ID() && caller.ProviderGeneration == provider.Generation
}

// callable is the execution boundary. A held consumer awaiting host approval
// may probe its dependency but must not invoke public service operations, and
// a sealed candidate that was never published has no execution authority.
func (s Service) callable() bool {
	if !s.Available() {
		return false
	}
	if s.consumer == nil {
		return true
	}
	if s.consumer.held.Load() {
		return false
	}
	return !s.consumer.sealed.Load() || s.consumer.Active()
}

// Call invokes a legacy plugin-local export. Public services are addressed by
// stable service name and operation with CallOperation.
func (s Service) Call(parent context.Context, input any) (value any, err error) {
	if s.call == nil {
		if !s.callable() {
			return nil, ErrRetired
		}
		return nil, ErrOperation
	}
	return s.invoke(parent, s.call, input)
}

// CallOperation invokes one named operation of a public service. Missing
// operations and stale or retired handles return errors, never panic.
func (s Service) CallOperation(parent context.Context, operation string, input any) (value any, err error) {
	if !s.callable() {
		return nil, ErrRetired
	}
	call := s.operations[operation]
	if call == nil {
		return nil, ErrOperation
	}
	return s.invoke(parent, call, input)
}

// invoke ties one operation to both generations. A stale handle can never
// acquire a replacement provider's authority. Results are checked again after
// blocking, including when an implementation ignored cancellation.
func (s Service) invoke(parent context.Context, call Handler, input any) (value any, err error) {
	if call == nil {
		return nil, ErrOperation
	}
	if !s.callable() {
		return nil, ErrRetired
	}
	// Pin both lifetimes until the call returns. Teardown cancels first,
	// then waits outside the graph lock before releasing resources.
	m := s.provider.manager
	m.mu.Lock()
	if !s.callable() {
		m.mu.Unlock()
		return nil, ErrRetired
	}
	s.provider.wg.Add(1)
	defer s.provider.wg.Done()
	var consumerCtx context.Context
	if s.consumer != nil {
		s.consumer.wg.Add(1)
		defer s.consumer.wg.Done()
		consumerCtx = s.consumer.ctx
	}
	m.mu.Unlock()
	// Never pass the caller's private context values (instance scope, send
	// hooks or request credentials) to another plugin generation. Keep only
	// cancellation and deadline, linked to both lifecycle contexts.
	ctx, cancel := detachedCallContext(parent, s.provider.ctx, consumerCtx)
	defer cancel()
	if s.consumer != nil {
		ctx = context.WithValue(ctx, serviceCallerKey{}, ServiceCaller{
			ConsumerID: s.consumer.ID(), ConsumerGeneration: s.consumer.Generation,
			ProviderID: s.provider.ID(), ProviderGeneration: s.provider.Generation,
		})
	}
	if !s.callable() {
		return nil, ErrRetired
	}
	if err := firstContextError(parent, s.provider.ctx, consumerCtx, ctx); err != nil {
		return nil, err
	}
	defer func() {
		if recover() != nil {
			err = errors.New("service panic")
			s.provider.Fail(err)
			value = nil
		}
	}()
	value, err = call(ctx, input)
	if !s.callable() {
		return nil, ErrRetired
	}
	// The detached context links cancellation asynchronously. Recheck every
	// source synchronously so a callback that cancels and returns a value in
	// the same turn cannot deliver a late result.
	if err := firstContextError(parent, s.provider.ctx, consumerCtx, ctx); err != nil {
		return nil, err
	}
	return value, err
}

func firstContextError(contexts ...context.Context) error {
	for _, ctx := range contexts {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// ServiceCaller is the host-derived identity of the consumer and provider
// generations participating in one public service call. It is filled by the
// lifecycle manager, never from caller-supplied context values or operation
// input, and is the only caller identity a provider may trust.
type ServiceCaller struct {
	ConsumerID         string
	ConsumerGeneration uint64
	ProviderID         string
	ProviderGeneration uint64
}

type serviceCallerKey struct{}

// ServiceCallerFromContext returns the host-derived caller identity attached
// by Service.invoke. It is absent outside a public service call.
func ServiceCallerFromContext(ctx context.Context) (ServiceCaller, bool) {
	if ctx == nil {
		return ServiceCaller{}, false
	}
	caller, ok := ctx.Value(serviceCallerKey{}).(ServiceCaller)
	return caller, ok && caller.ConsumerID != ""
}

// CallPathMarker is an opaque, non-authorizing marker used only to reject a
// reentrant call back into the same extension VM. It carries no identity,
// pointer or authority and is safe to preserve across detached boundaries.
type CallPathMarker uint64

type callPathMarkerKey struct{}

// WithCallPathMarker returns a context carrying the marker chain plus one
// marker. A marker never grants access and is unexported from guest code.
func WithCallPathMarker(ctx context.Context, marker CallPathMarker) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if marker == 0 || HasCallPathMarker(ctx, marker) {
		return ctx
	}
	existing := callPathMarkers(ctx)
	next := make([]CallPathMarker, len(existing)+1)
	copy(next, existing)
	next[len(existing)] = marker
	return context.WithValue(ctx, callPathMarkerKey{}, next)
}

func callPathMarkers(ctx context.Context) []CallPathMarker {
	if ctx == nil {
		return nil
	}
	markers, _ := ctx.Value(callPathMarkerKey{}).([]CallPathMarker)
	return markers
}

// HasCallPathMarker reports whether the marker chain contains marker.
func HasCallPathMarker(ctx context.Context, marker CallPathMarker) bool {
	if marker == 0 {
		return false
	}
	for _, existing := range callPathMarkers(ctx) {
		if existing == marker {
			return true
		}
	}
	return false
}

// CarryCallPathMarkers copies only the internal anti-recursion marker chains
// from the direct sources into target, merging duplicates. Every other context
// value stays discarded.
func CarryCallPathMarkers(target context.Context, sources ...context.Context) context.Context {
	if target == nil {
		target = context.Background()
	}
	var merged []CallPathMarker
	for _, source := range sources {
		for _, marker := range callPathMarkers(source) {
			if marker == 0 {
				continue
			}
			found := false
			for _, existing := range merged {
				if existing == marker {
					found = true
					break
				}
			}
			if !found {
				merged = append(merged, marker)
			}
		}
	}
	if len(merged) == 0 {
		return target
	}
	return context.WithValue(target, callPathMarkerKey{}, merged)
}

// detachedCallContext preserves deadlines and cancellation from parent and the
// lifecycle contexts while discarding every context value. Values carry host
// scope, credentials and run hooks that must not cross a plugin boundary. Only
// the non-authorizing anti-recursion marker chain is explicitly carried from
// the direct parent.
func detachedCallContext(parent context.Context, linked ...context.Context) (context.Context, context.CancelFunc) {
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
	ctx = CarryCallPathMarkers(ctx, parent)
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

type Run struct {
	Generation       uint64
	manager          *Manager
	owner            *slot
	ctx              context.Context
	cancel           context.CancelFunc
	active           atomic.Bool
	held             atomic.Bool // activation waits for a host persistence barrier
	sealed           atomic.Bool
	prepared         bool // manager.mu
	required         map[Key]Service
	requiredServices map[string]Service            // required public service handles by name
	exports          map[string]Handler            // private plugin-local exports
	providedServices map[string]map[string]Handler // public service operations, immutable after activation
	// Only the synchronous activation function can stage registrations.
	publish          func(context.Context, *Run) error
	preparePublish   func(context.Context, *Run) (func(), func(context.Context, *Run) error, error)
	diagnostic       func(error)
	cleanup          []func() error
	unownedDrain     bool // manager.mu, fault drain that does not hold a tombstone
	reportOnce       sync.Once
	workers          []func(context.Context) error
	workersStarted   bool // manager.mu
	publishing       bool // manager.mu, preparePublish runs without the graph lock
	wg               sync.WaitGroup
	optional         map[Key]Service    // manager.mu
	optionalServices map[string]Service // manager.mu
	changes          []change           // manager.mu
	wake             chan struct{}
	finished         chan struct{}
	finishOnce       sync.Once
	finishErr        error
	waiters          []*Run // manager.mu, written before the run enters drain
}

func (r *Run) Context() context.Context { return r.ctx }
func (r *Run) Active() bool             { return r.active.Load() && r.ctx.Err() == nil }
func (r *Run) ID() string               { return r.owner.def.ID }

// Hold reserves the host registrations during preflight but keeps services,
// workers and notifications private until the host confirms durable approval.
// Only the initial activation may be held, never a live replacement.
func (r *Run) Hold() error {
	if r.sealed.Load() {
		return ErrConflict
	}
	r.held.Store(true)
	return nil
}

func (r *Run) Release() error {
	if err := r.ReleasePending(); err != nil {
		return err
	}
	r.manager.Reconcile()
	return nil
}

// ReleasePending publishes the held generation without starting dependent
// reconciliation. Hosts holding management locks use this and call Reconcile
// after releasing them, so dependent cleanup can reenter management safely.
func (r *Run) ReleasePending() error {
	m := r.manager
	m.mu.Lock()
	if !r.held.Load() || r.owner.live != r || r.ctx.Err() != nil || m.closed {
		m.mu.Unlock()
		return ErrRetired
	}
	r.held.Store(false)
	r.active.Store(true)
	m.startRunLocked(r)
	m.notifyLocked()
	m.mu.Unlock()
	return nil
}

// Enter pins a caller-managed callback until it leaves. It must respect
// Context cancellation and use Fail (not synchronous self-disposal) on fault.
func (r *Run) Enter() (func(), bool) {
	m := r.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if !r.Active() {
		return nil, false
	}
	r.wg.Add(1)
	return r.wg.Done, true
}

func (r *Run) uses(old *Run) bool {
	for _, s := range r.required {
		if s.provider == old {
			return true
		}
	}
	for _, s := range r.requiredServices {
		if s.provider == old {
			return true
		}
	}
	return false
}

// Provide, Own, Stage and Go are for use during activation only. A disposer
// must be registered immediately upon acquisition, before the next failure.
func (r *Run) Provide(name string, h Handler) error {
	if r.sealed.Load() || name == "" || h == nil || r.exports[name] != nil {
		return ErrConflict
	}
	r.exports[name] = h
	return nil
}

// ProvideService publishes one public service contract with named operations.
// The service name must be declared in Definition.ProvidesServices; every
// declared service must be provided exactly once before activation returns.
// Publication itself is atomic at commit, so a later conflict leaves no partial
// service registration.
func (r *Run) ProvideService(name string, operations map[string]Handler) error {
	if r.sealed.Load() || !validServiceName(name) || !slices.Contains(r.owner.def.ProvidesServices, name) || len(operations) == 0 || r.providedServices[name] != nil {
		return ErrConflict
	}
	published := make(map[string]Handler, len(operations))
	for operation, h := range operations {
		if !validServiceName(operation) || h == nil {
			return ErrConflict
		}
		published[operation] = h
	}
	r.providedServices[name] = published
	return nil
}

// Own registers cleanup for resources acquired by this generation. A disposer
// releases only those resources. Dependency services grant use of exports, not
// authority to manage their provider; disposers must not capture a host Manager
// and synchronously disable, remove, or replace an upstream plugin. Host
// management initiates those cascades outside cleanup. This is a trusted-host
// calling convention, not a sandbox against arbitrary Go closures.
func (r *Run) Own(dispose func() error) error {
	if r.sealed.Load() || dispose == nil {
		return ErrConflict
	}
	r.cleanup = append(r.cleanup, dispose)
	return nil
}
func (r *Run) Stage(publish func(context.Context, *Run) error, diagnostic func(error)) error {
	if r.sealed.Load() || publish == nil || r.publish != nil || r.preparePublish != nil {
		return ErrConflict
	}
	r.publish = publish
	r.diagnostic = diagnostic
	return nil
}

// StagePrepared splits a potentially blocking adapter acquisition from its
// final registry swap. prepare runs without the graph lock, so unrelated slots
// remain responsive while an old generation commits SQL or collection state.
// commit must be short, nonblocking and reentrancy-free; release is always
// called exactly once before drain or abort.
func (r *Run) StagePrepared(
	prepare func(context.Context, *Run) (release func(), commit func(context.Context, *Run) error, err error),
	diagnostic func(error),
) error {
	if r.sealed.Load() || prepare == nil || r.publish != nil || r.preparePublish != nil {
		return ErrConflict
	}
	r.preparePublish = prepare
	r.diagnostic = diagnostic
	return nil
}
func (r *Run) Go(work func(context.Context) error) error {
	if r.sealed.Load() || work == nil {
		return ErrConflict
	}
	r.workers = append(r.workers, work)
	return nil
}
func (r *Run) Every(interval time.Duration, tick func(context.Context) error) error {
	if interval <= 0 || tick == nil {
		return ErrConflict
	}
	return r.Go(func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if !r.Active() {
					return nil
				}
				if err := tick(ctx); err != nil {
					return err
				}
			}
		}
	})
}

func (r *Run) Service(key Key) Service {
	if s, ok := r.required[key]; ok {
		s.consumer = r
		return s
	}
	if !slices.Contains(r.owner.def.Optional, key) {
		return Service{}
	}
	m := r.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.service(key)
	s.consumer = r
	return s
}

// ServiceByName returns the generation-pinned handle for a required or optional
// public service dependency. Optional lookups are live views; required lookups
// stay bound to the provider generation captured at activation.
func (r *Run) ServiceByName(name string) Service {
	if s, ok := r.requiredServices[name]; ok {
		s.consumer = r
		return s
	}
	if !slices.Contains(r.owner.def.OptionalServices, name) {
		return Service{}
	}
	m := r.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.serviceByName(name)
	s.consumer = r
	return s
}

// Fail is safe from inside a worker or service. Revoke immediately and
// perform teardown off the failing callback's stack so it never joins itself.
func (r *Run) Fail(err error) {
	if err == nil {
		return
	}
	m := r.manager
	m.mu.Lock()
	if m.closed || r.owner.live != r {
		m.mu.Unlock()
		return
	}
	r.owner.failure = err
	r.owner.failureRun = r
	r.unownedDrain = true
	var retired, pending []*Run
	m.detach(r.owner, &retired, &pending)
	m.notifyLocked()
	m.mu.Unlock()
	owner, origin := r.owner, r
	go func() {
		_ = m.drainReport(retired, func(_ *Run, cleanupErr error) {
			if cleanupErr == nil {
				return
			}
			diagnostic := fmt.Errorf("plugin cleanup: %w", cleanupErr)
			// Keep the failure visible on this slot while it still owns the ID
			// and this generation owns public status. Never leak it into a
			// successor's public failure state.
			if m.slots[owner.def.ID] != owner {
				owner.failure = errors.Join(owner.failure, diagnostic)
				return
			}
			if owner.failureRun == origin {
				owner.failure = errors.Join(owner.failure, diagnostic)
			}
		})
		for _, waiting := range pending {
			<-waiting.finished
		}
		m.reconcile()
	}()
}

func (r *Run) start() {
	if (len(r.owner.def.Optional) != 0 && r.owner.def.Changed != nil) ||
		(len(r.owner.def.OptionalServices) != 0 && r.owner.def.ChangedService != nil) {
		r.workers = append(r.workers, r.observe)
	}
	for _, worker := range r.workers {
		r.wg.Go(func() {
			defer func() {
				if recover() != nil {
					r.Fail(errors.New("plugin worker panic"))
				}
			}()
			if !r.Active() {
				return
			}
			if err := worker(r.ctx); err != nil && r.Active() {
				r.Fail(err)
			}
		})
	}
}

func (r *Run) dispose() error {
	r.wg.Wait()
	var err error
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		cleanup := r.cleanup[i]
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					if failure, ok := recovered.(error); ok {
						err = errors.Join(err, fmt.Errorf("plugin cleanup panic: %w", failure))
					} else {
						err = errors.Join(err, fmt.Errorf("plugin cleanup panic: %v", recovered))
					}
				}
			}()
			err = errors.Join(err, cleanup())
		}()
	}
	return err
}

// reportCleanup delivers a disposal failure once to the hosting adapter outside
// the graph lock. It is called by the owner of finishOnce after the run is
// marked complete; other waiters observe the already-reported error.
func (r *Run) reportCleanup() {
	if r.finishErr == nil || r.diagnostic == nil {
		return
	}
	r.reportOnce.Do(func() {
		func() {
			defer func() { _ = recover() }()
			r.diagnostic(fmt.Errorf("plugin cleanup: %w", r.finishErr))
		}()
	})
}

type change struct {
	key         Key
	service     Service
	serviceName string
	public      bool
}

// Queue notifications while committing. No observer runs under manager.mu.
func (m *Manager) notifyLocked() {
	for _, s := range m.slots {
		r := s.live
		if r == nil || r.held.Load() {
			continue
		}
		if s.def.Changed != nil {
			for _, key := range s.def.Optional {
				next := m.service(key)
				if r.optional[key].provider == next.provider {
					continue
				}
				next.consumer = r
				r.optional[key] = next
				r.changes = append(r.changes, change{key: key, service: next})
				select {
				case r.wake <- struct{}{}:
				default:
				}
			}
		}
		if s.def.ChangedService != nil {
			for _, name := range s.def.OptionalServices {
				next := m.serviceByName(name)
				if r.optionalServices[name].provider == next.provider {
					continue
				}
				next.consumer = r
				r.optionalServices[name] = next
				r.changes = append(r.changes, change{service: next, serviceName: name, public: true})
				select {
				case r.wake <- struct{}{}:
				default:
				}
			}
		}
	}
}
func (r *Run) observe(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
			r.manager.mu.Lock()
			changes := r.changes
			r.changes = nil
			r.manager.mu.Unlock()
			for _, c := range changes {
				if !r.Active() {
					return nil
				}
				if c.public {
					if r.owner.def.ChangedService != nil {
						r.owner.def.ChangedService(r, c.serviceName, c.service)
					}
					continue
				}
				if r.owner.def.Changed != nil {
					r.owner.def.Changed(r, c.key, c.service)
				}
			}
		}
	}
}
