// Package pluginlife manages the service graph and generations of one instance.
// Definitions and bindings are host-owned. No guest code receives the manager.
package pluginlife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

type Source string

const (
	Native  Source = "native"
	Bundled Source = "bundled"
	Local   Source = "local"
)

// Key addresses an exact export. There is no implicit provider selection.
type Key struct{ Plugin, Name string }

type Definition struct {
	ID, Version        string
	Source             Source
	Requires, Optional []Key
	Activate           func(context.Context, *Run) error
	Changed            func(*Run, Key, Service)
}

type State string

const (
	Disabled State = "disabled"
	Waiting  State = "waiting"
	Starting State = "starting"
	Active   State = "active"
	Failed   State = "failed"
)

type Status struct {
	ID, Version string
	Source      Source
	Enabled     bool
	State       State
	Generation  uint64
	Err         error
}

var (
	ErrRetired  = errors.New("plugin generation no longer available")
	ErrConflict = errors.New("plugin lifecycle conflict")
	ErrCycle    = errors.New("required service dependency cycle")
)

type slot struct {
	def             Definition
	enabled         bool
	failure         error
	live, preparing *Run
	draining        int
}

type Manager struct {
	mu        sync.Mutex
	parent    context.Context
	sequence  *atomic.Uint64
	slots     map[string]*slot
	pending   sync.WaitGroup // additions under mu, no new work after closed
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func New(parent context.Context, sequence *atomic.Uint64) *Manager {
	if sequence == nil {
		sequence = new(atomic.Uint64)
	}
	return &Manager{parent: parent, sequence: sequence, slots: make(map[string]*slot)}
}

func (m *Manager) Status(id string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.slots[id]
	if s == nil {
		return Status{}, false
	}
	status := Status{ID: id, Source: s.def.Source, Version: s.def.Version, Enabled: s.enabled, Err: s.failure}
	switch {
	case s.live != nil && s.live.held:
		status.State = Starting
	case s.live != nil:
		status.State = Active
		status.Generation = s.live.Generation
	case !s.enabled:
		status.State = Disabled
	case s.failure != nil:
		status.State = Failed
	case s.preparing != nil:
		status.State = Starting
	default:
		status.State = Waiting
	}
	return status, true
}

func (m *Manager) Register(ctx context.Context, d Definition, enabled bool) error {
	if d.ID == "" || d.Version == "" || d.Activate == nil || (d.Source != Native && d.Source != Local && d.Source != Bundled) {
		return ErrConflict
	}
	seen := make(map[Key]bool)
	for _, key := range slices.Concat(d.Requires, d.Optional) {
		if key.Plugin == "" || key.Name == "" || seen[key] {
			return ErrConflict
		}
		seen[key] = true
	}
	d.Requires = slices.Clone(d.Requires)
	d.Optional = slices.Clone(d.Optional)
	m.mu.Lock()
	if m.closed || m.slots[d.ID] != nil {
		m.mu.Unlock()
		return ErrConflict
	}
	m.slots[d.ID] = &slot{def: d, enabled: enabled}
	// Only edges reachable from the new vertex can complete a cycle.
	visited := make(map[string]bool)
	var cycle func(string) bool
	cycle = func(id string) bool {
		if id == d.ID {
			return true
		}
		if visited[id] || m.slots[id] == nil {
			return false
		}
		visited[id] = true
		for _, dep := range m.slots[id].def.Requires {
			if cycle(dep.Plugin) {
				return true
			}
		}
		return false
	}
	for _, key := range d.Requires {
		if cycle(key.Plugin) {
			delete(m.slots, d.ID)
			m.mu.Unlock()
			return ErrCycle
		}
	}
	r := m.reserve(m.slots[d.ID])
	m.mu.Unlock()
	return m.launch(ctx, r)
}

// Enable also permits an explicit retry of a failed activation. An unrelated
// service change must never repeat a failed activation or business operation.
func (m *Manager) Enable(ctx context.Context, id string) error {
	m.mu.Lock()
	s := m.slots[id]
	if m.closed || s == nil {
		m.mu.Unlock()
		return ErrConflict
	}
	s.enabled = true
	s.failure = nil
	var r *Run
	if s.live == nil {
		r = m.reserve(s)
	}
	m.mu.Unlock()
	return m.launch(ctx, r)
}
func (m *Manager) Disable(id string) error { return m.stop(id, false) }
func (m *Manager) Remove(id string) error  { return m.stop(id, true) }

func (m *Manager) stop(id string, remove bool) error {
	m.mu.Lock()
	s := m.slots[id]
	if m.closed || s == nil || (remove && s.def.Source == Native) {
		m.mu.Unlock()
		return ErrConflict
	}
	s.enabled = false
	s.failure = nil
	var retired []*Run
	m.detach(s, &retired)
	if remove {
		delete(m.slots, id)
	}
	m.notifyLocked()
	m.mu.Unlock()
	err := m.drain(retired)
	m.reconcile()
	return err
}

// Invalidate the whole required subtree before any disposer runs. Preparing
// consumers are canceled too, including a candidate racing a provider swap.
func (m *Manager) detach(s *slot, retired *[]*Run) {
	if s.preparing != nil {
		candidate := s.preparing
		candidate.cancel()
		if candidate.prepared {
			s.preparing = nil
			s.draining++
			*retired = append(*retired, candidate)
		}
	}
	old := s.live
	if old == nil {
		return
	}
	s.live = nil
	old.active.Store(false)
	old.cancel()
	s.draining++
	m.pending.Add(1)
	for _, dep := range m.slots {
		if dep.preparing != nil && dep.preparing.uses(old) {
			dep.preparing.cancel()
		}
		if dep.live != nil && dep.live.uses(old) {
			m.detach(dep, retired)
		}
	}
	*retired = append(*retired, old)
}

func (m *Manager) drain(retired []*Run) error {
	var err error
	for _, r := range retired {
		err = errors.Join(err, r.dispose())
		m.mu.Lock()
		r.owner.draining--
		m.mu.Unlock()
		m.pending.Done()
	}
	return err
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		var retired []*Run
		for _, s := range m.slots {
			s.enabled = false
			m.detach(s, &retired)
		}
		m.mu.Unlock()
		m.closeErr = m.drain(retired)
		m.pending.Wait()
	})
	return m.closeErr
}

func (m *Manager) service(key Key) Service {
	if s := m.slots[key.Plugin]; s != nil && s.live != nil && !s.live.held {
		if call := s.live.exports[key.Name]; call != nil {
			return Service{provider: s.live, call: call}
		}
	}
	return Service{}
}

func (m *Manager) reserve(s *slot) *Run {
	if m.closed || !s.enabled || s.failure != nil || s.preparing != nil || s.draining != 0 || m.parent.Err() != nil {
		return nil
	}
	deps := make(map[Key]Service)
	for _, key := range s.def.Requires {
		h := m.service(key)
		if h.provider == nil {
			return nil
		}
		deps[key] = h
	}
	ctx, cancel := context.WithCancel(m.parent)
	r := &Run{Generation: m.sequence.Add(1), manager: m, owner: s, ctx: ctx, cancel: cancel, required: deps, exports: make(map[string]Handler), optional: make(map[Key]Service), wake: make(chan struct{}, 1)}
	s.preparing = r
	m.pending.Add(1)
	return r
}

// Concurrent callers can drive unrelated slots. The per-slot reservation is
// held across initialization and rollback, never the graph mutex.
func (m *Manager) launch(ctx context.Context, r *Run) error {
	if r == nil {
		return nil
	}
	err := r.activate(ctx)
	if err == nil {
		err = r.commit(ctx, nil)
	}
	m.reconcile()
	return err
}

func (m *Manager) reconcile() {
	for {
		m.mu.Lock()
		var next *Run
		for _, id := range slices.Sorted(maps.Keys(m.slots)) {
			s := m.slots[id]
			if s.live == nil {
				if next = m.reserve(s); next != nil {
					break
				}
			}
		}
		m.mu.Unlock()
		if next == nil {
			return
		}
		if next.activate(m.parent) == nil {
			_ = next.commit(m.parent, nil)
		}
	}
}

// Prepare builds a replacement without disturbing the published generation.
// The caller must commit or abort. In particular it may recheck durable
// approval and acquire an instance operation lock between prepare and commit.
func (m *Manager) Prepare(ctx context.Context, id string, expected uint64) (*Run, error) {
	m.mu.Lock()
	s := m.slots[id]
	if s == nil || s.live == nil || s.live.held || s.live.Generation != expected {
		m.mu.Unlock()
		return nil, ErrConflict
	}
	r := m.reserve(s)
	m.mu.Unlock()
	if r == nil {
		return nil, ErrConflict
	}
	if err := r.activate(ctx); err != nil {
		m.reconcile()
		return nil, err
	}
	m.mu.Lock()
	r.prepared = true
	invalid := r.ctx.Err() != nil || ctx.Err() != nil
	m.mu.Unlock()
	if invalid {
		_ = r.Abort()
		return nil, ErrRetired
	}
	return r, nil
}

func (r *Run) activate(parent context.Context) (err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	defer func() {
		r.sealed.Store(true)
		if recover() != nil {
			err = errors.New("plugin activation panic")
		}
		if err != nil {
			err = errors.Join(err, r.abort(err))
		}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	return r.owner.def.Activate(ctx, r)
}

func (r *Run) Abort() error {
	err := r.abort(nil)
	r.manager.reconcile()
	return err
}
func (r *Run) abort(cause error) error {
	m, s := r.manager, r.owner
	m.mu.Lock()
	if s.preparing != r {
		m.mu.Unlock()
		return ErrConflict
	}
	if s.live == nil && r.ctx.Err() == nil {
		s.failure = cause
	}
	s.preparing = nil
	s.draining++
	r.cancel()
	m.mu.Unlock()
	return m.drain([]*Run{r})
}

func (r *Run) Commit(ctx context.Context) error { return r.CommitLocked(ctx, nil) }

// CommitLocked releases an optional host publication lock immediately after
// visibility changes, before any disposer, worker join or dependent startup.
func (r *Run) CommitLocked(ctx context.Context, unlock func()) error {
	err := r.commit(ctx, unlock)
	r.manager.reconcile()
	return err
}
func (r *Run) commit(ctx context.Context, unlock func()) error {
	m, s := r.manager, r.owner
	m.mu.Lock()
	release := func() {
		m.mu.Unlock()
		if unlock != nil {
			unlock()
		}
	}
	if s.preparing != r {
		release()
		return ErrConflict
	}
	err := ctx.Err()
	if m.closed || r.ctx.Err() != nil || !s.enabled || m.slots[s.def.ID] != s {
		err = ErrRetired
	}
	if r.held && s.live != nil {
		err = ErrConflict
	}
	var retired []*Run
	// publish is a trusted adapter operation only. It commits staged handles
	// against the expected predecessor. It cannot call plugin code or reenter.
	if err == nil && r.publish != nil {
		func() {
			defer func() {
				if recover() != nil {
					err = errors.New("plugin publication panic")
				}
			}()
			err = r.publish(ctx, s.live)
		}()
	}
	if err != nil {
		release()
		return errors.Join(err, r.abort(err))
	}
	s.preparing = nil
	m.detach(s, &retired)
	s.live = r
	if !r.held {
		r.active.Store(true)
		r.start()
		m.notifyLocked()
	}
	release()
	defer m.pending.Done()
	// Publication is irreversible. Never report a retired disposer failure as
	// a failed replacement: callers might repeat a committed operation.
	if err := m.drain(retired); err != nil && r.diagnostic != nil {
		r.diagnostic(fmt.Errorf("retire previous generation: %w", err))
	}
	return nil
}
