// Package pluginlife manages the service graph and generations of one instance.
// Definitions and bindings are host-owned. No guest code receives the manager.
// A dependency grants use of a provider's exports, never authority to stop or
// remove it. Host management initiates cascades: affected dependents are revoked
// and cleaned up before their providers release.
package pluginlife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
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
	// ProvidesServices, RequiresServices and OptionalServices address stable
	// public service names instead of plugin-local exports. A public service
	// name is independent of the plugin ID and of its operation names.
	// ProvidesServices is a static declaration: activation must publish each
	// declared service exactly once, and conflict/cycle checks use the
	// declaration before any irreversible publication stage runs.
	ProvidesServices []string
	RequiresServices []string
	OptionalServices []string
	Activate         func(context.Context, *Run) error
	Changed          func(*Run, Key, Service)
	ChangedService   func(*Run, string, Service)
	// MergeBackup is an optional owner-scoped pure-data merge capability. It
	// receives detached JSON snapshots and must not access SQL or host APIs;
	// archive/JS artifacts can never populate this host-only field.
	MergeBackup func(context.Context, []byte, []byte) ([]byte, error)
	// MergeBackupVersion optionally declares the highest owner data version
	// this merge implementation accepts (0 means undeclared).
	MergeBackupVersion int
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
	// ErrOperation is returned when a public service handle has no matching
	// operation. Call errors are ordinary values; malformed calls never panic.
	ErrOperation = errors.New("service operation unavailable")
)

// ServiceConflict is the structured diagnosis for an occupied public service
// name. It wraps ErrConflict so existing lifecycle callers keep working.
type ServiceConflict struct {
	Service             string
	ProviderID          string
	ProviderGeneration  uint64
	CandidateID         string
	CandidateGeneration uint64
}

func (e *ServiceConflict) Error() string {
	return fmt.Sprintf("public service %q is already provided by %s generation %d; candidate %s generation %d conflicts", e.Service, e.ProviderID, e.ProviderGeneration, e.CandidateID, e.CandidateGeneration)
}
func (e *ServiceConflict) Unwrap() error { return ErrConflict }

// CycleError reports the plugin path and required service edges that form a
// dependency cycle. It wraps ErrCycle.
type CycleError struct {
	Path     []string
	Services []string // one edge label per Path hop; empty for legacy Key edges
}

func (e *CycleError) Error() string {
	parts := make([]string, 0, len(e.Path)*2)
	for i, id := range e.Path {
		if i > 0 {
			if service := e.Services[i-1]; service != "" {
				parts = append(parts, " -["+service+"]-> ")
			} else {
				parts = append(parts, " -> ")
			}
		}
		parts = append(parts, id)
	}
	return fmt.Sprintf("%v: %s", ErrCycle, strings.Join(parts, ""))
}
func (e *CycleError) Unwrap() error { return ErrCycle }

// ServiceStatus describes the actual live provider and generation of one
// public service name. Operations are returned sorted for stable diagnostics.
type ServiceStatus struct {
	Name       string
	ProviderID string
	Generation uint64
	Operations []string
	Held       bool
}

type slot struct {
	def             Definition
	enabled         bool
	failure         error
	failureRun      *Run // manager.mu, generation whose failure owns public status
	live, preparing *Run
	candidate       *Run        // manager.mu, unpublished candidate until publish or disposal finish
	cycle           *CycleError // manager.mu, waiting dependency diagnosis, not a failure
	draining        int
	ownedDraining   int // manager.mu, normal generations that keep the tombstone
	removed         bool
}

type Manager struct {
	mu         sync.Mutex
	parent     context.Context
	stopParent func() bool
	sequence   *atomic.Uint64
	slots      map[string]*slot
	removing   map[string]*slot
	// services maps a public service name to its actual provider generation.
	// Entries are added only at commit and removed before dependents drain.
	services  map[string]*Run
	runs      map[*Run]struct{}
	pending   sync.WaitGroup // additions under mu, no new work after closed
	closed    bool
	started   bool
	closeOnce sync.Once
	closeErr  error
	// intentMu serializes explicit enable/disable intent changes and their
	// optional host-owned persistence. Close takes it before detaching or
	// marking closed, so a retired graph can never write stale intent after
	// its replacement starts. Generic lifecycle never imports persistence.
	intentMu      sync.Mutex
	persistIntent func(context.Context, string, bool) error
}

// SetIntentPersister installs an optional host callback for explicit
// Enable/Disable calls. Registration, cancellation, reconciliation and close
// never call it, so transient runtime states are not persisted as user intent.
func (m *Manager) SetIntentPersister(persist func(context.Context, string, bool) error) {
	m.intentMu.Lock()
	defer m.intentMu.Unlock()
	m.persistIntent = persist
}

func (m *Manager) persistIntentChange(ctx context.Context, id string, enabled bool) error {
	if m.persistIntent == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.persistIntent(ctx, id, enabled)
}

func New(parent context.Context, sequence *atomic.Uint64) *Manager {
	return newManager(parent, sequence, true)
}

// NewDeferred keeps registrations and passive services live while withholding
// all workers and optional notifications until Start admits the published runtime.
func NewDeferred(parent context.Context, sequence *atomic.Uint64) *Manager {
	return newManager(parent, sequence, false)
}

func newManager(parent context.Context, sequence *atomic.Uint64, started bool) *Manager {
	if parent == nil {
		parent = context.Background()
	}
	if sequence == nil {
		sequence = new(atomic.Uint64)
	}
	m := &Manager{
		parent: parent, sequence: sequence, slots: make(map[string]*slot),
		removing: make(map[string]*slot), services: make(map[string]*Run),
		runs: make(map[*Run]struct{}), started: started,
	}
	m.stopParent = context.AfterFunc(parent, m.parentCanceled)
	return m
}

func (m *Manager) Status(id string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCyclesLocked()
	s := m.slots[id]
	if s == nil {
		return Status{}, false
	}
	status := Status{ID: id, Source: s.def.Source, Version: s.def.Version, Enabled: s.enabled, Err: s.failure}
	switch {
	case s.live != nil && s.live.held.Load() && s.live.ctx.Err() == nil:
		status.State = Starting
	case s.live != nil:
		if s.live.Active() {
			status.State = Active
			status.Generation = s.live.Generation
		} else {
			status.State = Failed
			if status.Err == nil {
				if err := s.live.ctx.Err(); err != nil {
					status.Err = err
				} else {
					status.Err = ErrRetired
				}
			}
		}
	case !s.enabled:
		status.State = Disabled
	case s.failure != nil:
		status.State = Failed
	case s.preparing != nil:
		status.State = Starting
	default:
		status.State = Waiting
		if status.Err == nil && s.cycle != nil {
			status.Err = s.cycle
		}
	}
	return status, true
}

// MergeBackup returns an explicitly registered local plugin merge capability
// for id. Capabilities are host-registered Go callbacks; guest scripts and
// archive bytes never populate them.
func (m *Manager) MergeBackup(id string) (func(context.Context, []byte, []byte) ([]byte, error), int, bool) {
	if m == nil || id == "" {
		return nil, 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.slots[id]
	if slot == nil || slot.def.MergeBackup == nil ||
		(slot.def.Source != Native && slot.def.Source != Local && slot.def.Source != Bundled) {
		return nil, 0, false
	}
	return slot.def.MergeBackup, slot.def.MergeBackupVersion, true
}

// OwnsRun reports whether r belongs to this exact manager generation graph.
// It is an assembly-binding check for host event subscriptions, not a grant of
// execution authority.
func (m *Manager) OwnsRun(r *Run) bool {
	return m != nil && r != nil && r.manager == m
}

// Start admits workers and optional observers for already live generations.
// Deferred managers keep passive management services available before this.
func (m *Manager) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.started {
		return
	}
	m.started = true
	for _, id := range slices.Sorted(maps.Keys(m.slots)) {
		if s := m.slots[id]; s != nil {
			m.startRunLocked(s.live)
		}
	}
}

func (m *Manager) startRunLocked(r *Run) {
	if r == nil || !m.started || r.held.Load() || r.workersStarted {
		return
	}
	r.workersStarted = true
	r.start()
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
	if err := validateDefinitionServices(d); err != nil {
		return err
	}
	d.Requires = slices.Clone(d.Requires)
	d.Optional = slices.Clone(d.Optional)
	d.ProvidesServices = slices.Clone(d.ProvidesServices)
	d.RequiresServices = slices.Clone(d.RequiresServices)
	d.OptionalServices = slices.Clone(d.OptionalServices)
	m.mu.Lock()
	if m.closed || m.slots[d.ID] != nil || m.removing[d.ID] != nil {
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
	if err := m.serviceCycleLocked(d.ID); err != nil {
		delete(m.slots, d.ID)
		m.mu.Unlock()
		return err
	}
	r := m.reserve(m.slots[d.ID])
	m.mu.Unlock()
	return m.launch(ctx, r)
}

func validServiceName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validateDefinitionServices(d Definition) error {
	provided := make(map[string]bool, len(d.ProvidesServices))
	for _, name := range d.ProvidesServices {
		if !validServiceName(name) || provided[name] {
			return ErrConflict
		}
		provided[name] = true
	}
	required := make(map[string]bool, len(d.RequiresServices))
	for _, name := range d.RequiresServices {
		if !validServiceName(name) || required[name] {
			return ErrConflict
		}
		required[name] = true
	}
	optional := make(map[string]bool, len(d.OptionalServices))
	for _, name := range d.OptionalServices {
		if !validServiceName(name) || required[name] || optional[name] {
			return ErrConflict
		}
		optional[name] = true
	}
	return nil
}

type dependencyEdge struct {
	to, service string
}

// serviceProvidersLocked resolves a public service name to the slot that can
// actually satisfy a required edge. A committed live provider wins over stale
// declarations (disabled or replaced plugins keep their static Definition).
// When no committed provider exists, enabled healthy declarations are the
// potential providers used to detect true waiting cycles such as A<->B.
func (m *Manager) serviceProvidersLocked(name string) []string {
	if provider := m.services[name]; provider != nil && provider.owner.live == provider && m.slots[provider.ID()] == provider.owner {
		return []string{provider.ID()}
	}
	var ids []string
	for _, id := range slices.Sorted(maps.Keys(m.slots)) {
		s := m.slots[id]
		if s == nil || !s.enabled || s.failure != nil {
			continue
		}
		if slices.Contains(s.def.ProvidesServices, name) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (m *Manager) dependencyEdgesLocked(id string) []dependencyEdge {
	s := m.slots[id]
	if s == nil {
		return nil
	}
	edges := make([]dependencyEdge, 0, len(s.def.Requires)+len(s.def.RequiresServices))
	for _, dep := range s.def.Requires {
		if m.slots[dep.Plugin] != nil {
			edges = append(edges, dependencyEdge{to: dep.Plugin})
		}
	}
	for _, name := range s.def.RequiresServices {
		for _, pid := range m.serviceProvidersLocked(name) {
			edges = append(edges, dependencyEdge{to: pid, service: name})
		}
	}
	return edges
}

// cycleFromLocked finds a required dependency cycle that contains start. A
// cycle among unrelated waiting declarations is a condition of those slots and
// must not reject a new compatible registration. Existing registrations were
// validated when added, so a new rejection only needs cycles through start.
func (m *Manager) cycleFromLocked(start string) *CycleError {
	if start == "" || m.slots[start] == nil {
		return nil
	}
	state := make(map[string]uint8) // 0 unseen, 1 on current path, 2 complete
	var stack, labels []string
	var found *CycleError
	var visit func(string) bool
	visit = func(id string) bool {
		state[id] = 1
		stack = append(stack, id)
		for _, edge := range m.dependencyEdgesLocked(id) {
			if edge.to == start {
				path := append(slices.Clone(stack), start)
				services := make([]string, len(stack))
				for j := 0; j < len(stack)-1; j++ {
					services[j] = labels[j]
				}
				services[len(services)-1] = edge.service
				found = &CycleError{Path: path, Services: services}
				stack = stack[:len(stack)-1]
				return true
			}
			if state[edge.to] != 0 {
				// A closed or in-progress cycle that does not contain start
				// belongs to waiting slots elsewhere in the graph.
				continue
			}
			labels = append(labels, edge.service)
			if visit(edge.to) {
				labels = labels[:len(labels)-1]
				stack = stack[:len(stack)-1]
				return true
			}
			labels = labels[:len(labels)-1]
		}
		state[id] = 2
		stack = stack[:len(stack)-1]
		return false
	}
	if !visit(start) {
		return nil
	}
	return found
}

// serviceCycleLocked checks the combined legacy/service required graph from a
// newly registered or enabled plugin. Only a cycle through start blocks that
// participant; unrelated waiting cycles are diagnosed without blocking others.
func (m *Manager) serviceCycleLocked(start string) error {
	found := m.cycleFromLocked(start)
	if found == nil {
		return nil
	}
	for _, service := range found.Services {
		if service != "" {
			return found
		}
	}
	return ErrCycle
}

// refreshCyclesLocked refreshes waiting diagnostics for enabled healthy slots
// that are not currently activating. Diagnostics are cleared when a live
// provider, disable, removal or alternative provider resolves the wait.
func (m *Manager) refreshCyclesLocked() {
	for id, s := range m.slots {
		if s == nil {
			continue
		}
		if !s.enabled || s.failure != nil || s.live != nil || s.preparing != nil || s.candidate != nil {
			s.cycle = nil
			continue
		}
		cycle := m.cycleFromLocked(id)
		if cycle != nil {
			hasService := false
			for _, service := range cycle.Services {
				if service != "" {
					hasService = true
					break
				}
			}
			if !hasService {
				cycle = nil
			}
		}
		s.cycle = cycle
	}
}

func (m *Manager) enableCycleLocked(s *slot) error {
	if s.live != nil {
		return nil
	}
	previousEnabled, previousFailure, previousFailureRun := s.enabled, s.failure, s.failureRun
	s.enabled, s.failure, s.failureRun = true, nil, nil
	err := m.serviceCycleLocked(s.def.ID)
	s.enabled, s.failure, s.failureRun = previousEnabled, previousFailure, previousFailureRun
	return err
}

func (m *Manager) enableSlotLocked(s *slot) (*Run, error) {
	if s.live == nil {
		previousEnabled, previousFailure, previousFailureRun := s.enabled, s.failure, s.failureRun
		s.enabled, s.failure, s.failureRun = true, nil, nil
		if err := m.serviceCycleLocked(s.def.ID); err != nil {
			s.enabled, s.failure, s.failureRun = previousEnabled, previousFailure, previousFailureRun
			return nil, err
		}
		return m.reserve(s), nil
	}
	s.enabled = true
	s.failure = nil
	s.failureRun = nil
	return nil, nil
}

func (m *Manager) stopSlotLocked(s *slot) ([]*Run, []*Run) {
	s.enabled = false
	s.failure = nil
	s.failureRun = nil
	var retired, pending []*Run
	m.detach(s, &retired, &pending)
	m.notifyLocked()
	return retired, pending
}

// Enable also permits an explicit retry of a failed activation. An unrelated
// service change must never repeat a failed activation or business operation.
func (m *Manager) Enable(ctx context.Context, id string) error {
	m.intentMu.Lock()
	m.mu.Lock()
	s := m.slots[id]
	if m.closed || s == nil {
		m.mu.Unlock()
		m.intentMu.Unlock()
		return ErrConflict
	}
	if m.persistIntent == nil || s.def.Source != Native {
		r, err := m.enableSlotLocked(s)
		m.mu.Unlock()
		m.intentMu.Unlock()
		if err != nil {
			return err
		}
		return m.launch(ctx, r)
	}
	if err := m.enableCycleLocked(s); err != nil {
		m.mu.Unlock()
		m.intentMu.Unlock()
		return err
	}
	m.mu.Unlock()
	if err := m.persistIntentChange(ctx, id, true); err != nil {
		m.intentMu.Unlock()
		return err
	}
	m.mu.Lock()
	if m.closed || m.slots[id] != s {
		m.mu.Unlock()
		m.intentMu.Unlock()
		return ErrConflict
	}
	r, err := m.enableSlotLocked(s)
	m.mu.Unlock()
	m.intentMu.Unlock()
	if err != nil {
		return err
	}
	return m.launch(ctx, r)
}

func (m *Manager) Disable(id string) error {
	m.intentMu.Lock()
	m.mu.Lock()
	s := m.slots[id]
	if m.closed || s == nil {
		m.mu.Unlock()
		m.intentMu.Unlock()
		return ErrConflict
	}
	if m.persistIntent == nil || s.def.Source != Native {
		retired, pending := m.stopSlotLocked(s)
		m.mu.Unlock()
		m.intentMu.Unlock()
		err := m.drainDetached(retired, pending)
		m.reconcile()
		return err
	}
	m.mu.Unlock()
	if err := m.persistIntentChange(context.Background(), id, false); err != nil {
		m.intentMu.Unlock()
		return err
	}
	m.mu.Lock()
	if m.closed || m.slots[id] != s {
		m.mu.Unlock()
		m.intentMu.Unlock()
		return ErrConflict
	}
	retired, pending := m.stopSlotLocked(s)
	m.mu.Unlock()
	m.intentMu.Unlock()
	err := m.drainDetached(retired, pending)
	m.reconcile()
	return err
}
func (m *Manager) Remove(id string) error {
	cleanup, err := m.RemoveDeferred(id)
	if err != nil {
		return err
	}
	return cleanup()
}

// Removing reports whether id is tombstoned while deferred removal cleanup is
// still pending. A successor with the same ID cannot register until cleanup
// completes and releases the tombstone.
func (m *Manager) Removing(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removing[id] != nil
}

// RemoveDeferred revokes the slot before returning and keeps a tombstone until
// cleanup completes, so an uninstall cannot race a same-ID registration.
// Callers that hold host management locks run the returned cleanup after
// releasing them. Failure-detached generations have no owned run left and keep
// the immediate reuse path needed for fault recovery.
func (m *Manager) RemoveDeferred(id string) (func() error, error) {
	m.mu.Lock()
	s := m.slots[id]
	if m.closed || s == nil || s.def.Source == Native {
		m.mu.Unlock()
		return nil, ErrConflict
	}
	s.enabled = false
	s.failure = nil
	s.failureRun = nil
	owned := s.live != nil || s.preparing != nil || s.candidate != nil || s.ownedDraining != 0
	var retired, pending []*Run
	m.detach(s, &retired, &pending)
	delete(m.slots, id)
	if owned {
		s.removed = true
		m.removing[id] = s
	}
	m.notifyLocked()
	m.mu.Unlock()
	return func() error {
		err := m.drainDetached(retired, pending)
		m.mu.Lock()
		m.finalizeRemovalLocked(s)
		m.mu.Unlock()
		m.reconcile()
		return err
	}, nil
}

func (m *Manager) finalizeRemovalLocked(s *slot) {
	if !s.removed || s.live != nil || s.preparing != nil || s.candidate != nil || s.ownedDraining != 0 {
		return
	}
	s.removed = false
	if m.removing[s.def.ID] == s {
		delete(m.removing, s.def.ID)
	}
}

// Invalidate the whole required subtree before any disposer runs. Preparing
// consumers are canceled too, including a candidate racing a provider swap.
// Providers publish their required consumer waiters before entering drain.
// Prepared non-publishing candidates are disposed by this caller; candidates
// still activating, publishing or already aborting are left to their executor
// and reported through pending so callers wait for the actual rollback.
func (m *Manager) detach(s *slot, retired, pending *[]*Run) {
	m.detachCandidate(s, retired, pending)
	old := s.live
	if old == nil {
		return
	}
	s.live = nil
	for name := range old.providedServices {
		if m.services[name] == old {
			delete(m.services, name)
		}
	}
	old.active.Store(false)
	old.cancel()
	s.draining++
	if !old.unownedDrain {
		s.ownedDraining++
	}
	m.pending.Add(1)
	for _, dep := range m.slots {
		if dep.live != nil && dep.live.uses(old) {
			m.detach(dep, retired, pending)
			continue
		}
		if candidate := unpublishedCandidate(dep); candidate != nil && candidate.uses(old) {
			m.detachCandidate(dep, retired, pending)
		}
	}
	*retired = append(*retired, old)
	for r := range m.runs {
		if r != old && r.uses(old) {
			old.waiters = append(old.waiters, r)
		}
	}
}

func unpublishedCandidate(s *slot) *Run {
	if s.preparing != nil {
		return s.preparing
	}
	if s.candidate != nil && s.candidate != s.live {
		return s.candidate
	}
	return nil
}

func (m *Manager) detachCandidate(s *slot, retired, pending *[]*Run) {
	candidate := unpublishedCandidate(s)
	if candidate == nil {
		return
	}
	candidate.cancel()
	if s.preparing == candidate && candidate.prepared && !candidate.publishing {
		s.preparing = nil
		s.draining++
		if !candidate.unownedDrain {
			s.ownedDraining++
		}
		*retired = append(*retired, candidate)
		return
	}
	*pending = append(*pending, candidate)
}

func (m *Manager) drainDetached(retired, pending []*Run) error {
	err := m.drain(retired)
	for _, r := range pending {
		<-r.finished
	}
	return err
}

func (m *Manager) drain(retired []*Run) error {
	return m.drainReport(retired, nil)
}

// drainReport runs the same exact-once disposal as drain. report runs with the
// graph lock held before pending completion, so asynchronous fault cleanup
// errors are visible to Status and Close waiters without a second replay.
func (m *Manager) drainReport(retired []*Run, report func(*Run, error)) error {
	if len(retired) == 0 {
		return nil
	}
	var err error
	for _, r := range retired {
		select {
		case <-r.finished:
			err = errors.Join(err, r.finishErr)
			continue
		default:
		}
		r.finishOnce.Do(func() {
			m.mu.Lock()
			waiters := slices.Clone(r.waiters)
			m.mu.Unlock()
			for _, waiter := range waiters {
				if waiter != r {
					<-waiter.finished
				}
			}
			r.finishErr = r.dispose()
			m.mu.Lock()
			if report != nil {
				report(r, r.finishErr)
			}
			if r.owner.candidate == r {
				r.owner.candidate = nil
			}
			r.owner.draining--
			if !r.unownedDrain {
				r.owner.ownedDraining--
			}
			delete(m.runs, r)
			m.finalizeRemovalLocked(r.owner)
			m.mu.Unlock()
			close(r.finished)
			r.reportCleanup()
			m.pending.Done()
		})
		err = errors.Join(err, r.finishErr)
	}
	return err
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		if m.stopParent != nil {
			m.stopParent()
		}
		m.intentMu.Lock()
		m.mu.Lock()
		m.closed = true
		var retired, pending []*Run
		for _, s := range m.slots {
			s.enabled = false
			m.detach(s, &retired, &pending)
		}
		m.mu.Unlock()
		m.intentMu.Unlock()
		m.closeErr = m.drainDetached(retired, pending)
		m.pending.Wait()
	})
	return m.closeErr
}

// Pausing the instance cancels the host lifetime. Revoke every active or
// preparing generation, but keep enabled intent so a rebuilt runtime restores
// the same durable approval instead of treating pause as an explicit disable.
func (m *Manager) parentCanceled() {
	cause := m.parent.Err()
	if cause == nil {
		cause = context.Canceled
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	var retired, pending []*Run
	for _, s := range m.slots {
		active := s.live != nil || s.preparing != nil || s.candidate != nil
		m.detach(s, &retired, &pending)
		if active && s.enabled && s.failure == nil {
			s.failure = cause
		}
		m.finalizeRemovalLocked(s)
	}
	for _, s := range m.removing {
		active := s.live != nil || s.preparing != nil || s.candidate != nil
		m.detach(s, &retired, &pending)
		if active && s.enabled && s.failure == nil {
			s.failure = cause
		}
		m.finalizeRemovalLocked(s)
	}
	m.notifyLocked()
	m.mu.Unlock()
	_ = m.drainDetached(retired, pending)
	m.reconcile()
}

func (m *Manager) service(key Key) Service {
	if s := m.slots[key.Plugin]; s != nil && s.live != nil && !s.live.held.Load() {
		if call := s.live.exports[key.Name]; call != nil {
			return Service{provider: s.live, call: call}
		}
	}
	return Service{}
}

// serviceByName is called with manager.mu held. A held or retired provider is
// never visible to a new consumer or optional observer; existing handles remain
// pinned to their original provider run.
func (m *Manager) serviceByName(name string) Service {
	provider := m.services[name]
	if provider == nil || provider.owner.live != provider || provider.held.Load() || !provider.Active() {
		return Service{}
	}
	operations := provider.providedServices[name]
	if len(operations) == 0 {
		return Service{}
	}
	return Service{provider: provider, operations: operations}
}

// ServiceStatus reports the mapped provider generation for a public service
// name, including a held generation whose services are not visible yet.
func (m *Manager) ServiceStatus(name string) (ServiceStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	provider := m.services[name]
	if provider == nil || provider.owner.live != provider || provider.owner.def.ID != provider.ID() {
		return ServiceStatus{}, false
	}
	operations := provider.providedServices[name]
	if len(operations) == 0 {
		return ServiceStatus{}, false
	}
	return ServiceStatus{
		Name:       name,
		ProviderID: provider.ID(),
		Generation: provider.Generation,
		Operations: slices.Sorted(maps.Keys(operations)),
		Held:       provider.held.Load(),
	}, true
}

func (m *Manager) reserve(s *slot) *Run {
	if m.closed || !s.enabled || s.failure != nil || s.preparing != nil || s.candidate != nil || s.draining != 0 || m.parent.Err() != nil {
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
	serviceDeps := make(map[string]Service, len(s.def.RequiresServices))
	for _, name := range s.def.RequiresServices {
		h := m.serviceByName(name)
		if h.provider == nil {
			return nil
		}
		serviceDeps[name] = h
	}
	ctx, cancel := context.WithCancel(m.parent)
	r := &Run{
		Generation: m.sequence.Add(1), manager: m, owner: s, ctx: ctx, cancel: cancel,
		required: deps, requiredServices: serviceDeps, exports: make(map[string]Handler),
		providedServices: make(map[string]map[string]Handler),
		optional:         make(map[Key]Service), optionalServices: make(map[string]Service),
		wake: make(chan struct{}, 1), finished: make(chan struct{}),
	}
	s.preparing = r
	s.candidate = r
	m.runs[r] = struct{}{}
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

// Reconcile starts any enabled generations that became runnable after a host
// publication barrier. Callers must not hold host locks that cleanup reenters.
func (m *Manager) Reconcile() { m.reconcile() }

func (m *Manager) reconcile() {
	for {
		m.mu.Lock()
		m.refreshCyclesLocked()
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
	if s == nil || s.live == nil || s.live.held.Load() || s.live.Generation != expected {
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
	invalid := r.ctx.Err() != nil || ctx.Err() != nil
	var conflict error
	if !invalid {
		conflict = m.validateServicePublicationLocked(r)
	}
	if !invalid && conflict == nil {
		r.prepared = true
	}
	m.mu.Unlock()
	if invalid {
		_ = r.Abort()
		return nil, ErrRetired
	}
	if conflict != nil {
		if cleanupErr := r.Abort(); cleanupErr != nil {
			conflict = errors.Join(conflict, cleanupErr)
		}
		return nil, conflict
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
	if !r.unownedDrain {
		s.ownedDraining++
	}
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
	validate := func() error {
		err := ctx.Err()
		if m.closed || r.ctx.Err() != nil || !s.enabled || m.slots[s.def.ID] != s {
			err = ErrRetired
		}
		if r.held.Load() && s.live != nil {
			err = ErrConflict
		}
		if err == nil {
			err = m.validateServicePublicationLocked(r)
		}
		return err
	}
	if err := validate(); err != nil {
		release()
		return errors.Join(err, r.abort(err))
	}
	if r.preparePublish != nil {
		// Adapter preparation may wait for an old generation's commit gate
		// (SQL count or collection commit). Never hold the graph lock across
		// that wait, so unrelated Status, Enter and Fail calls progress. The
		// actual commit remains a short nonblocking swap under the graph lock.
		prior := s.live
		r.publishing = true
		m.mu.Unlock()
		// Prepare runs outside the graph lock, but must stop when either the
		// caller cancels or the candidate itself is revoked (for example when a
		// provider is disabled while preparation waits on ctx.Done). Keeping the
		// graph locked here would deadlock the revoking management call.
		prepareCtx, cancelPrepare := context.WithCancel(ctx)
		stopPrepare := context.AfterFunc(r.ctx, cancelPrepare)
		if r.ctx.Err() != nil {
			cancelPrepare()
		}
		releaseGate, commitFn, err := callPrepare(prepareCtx, prior, r.preparePublish)
		stopPrepare()
		cancelPrepare()
		m.mu.Lock()
		r.publishing = false
		if err == nil {
			if err = validate(); err == nil && s.live != prior {
				err = ErrRetired
			}
			if err == nil {
				err = callPublish(ctx, prior, commitFn)
			}
		}
		if err != nil {
			m.mu.Unlock()
			if releaseGate != nil {
				releaseGate()
			}
			if unlock != nil {
				unlock()
			}
			return errors.Join(err, r.abort(err))
		}
		if releaseGate != nil {
			releaseGate()
		}
		return m.finishCommitLocked(r, unlock)
	}
	if r.publish != nil {
		// An ordinary Stage performs an irreversible host publication inside
		// its callback. Keep the graph lock across it so validation and handle
		// replacement form one atomic step: cancellation before publication
		// keeps the old generation, and cancellation after it cannot retract
		// the new generation.
		prior := s.live
		if err := callPublish(ctx, prior, r.publish); err != nil {
			m.mu.Unlock()
			if unlock != nil {
				unlock()
			}
			return errors.Join(err, r.abort(err))
		}
		return m.finishCommitLocked(r, unlock)
	}
	return m.finishCommitLocked(r, unlock)
}

// validateServicePublicationLocked is called under manager.mu before any
// irreversible stage callback. It verifies the activation published exactly
// its static service declaration and that no other plugin generation owns a
// declared name. Same-ID replacement is the only allowed overlap with the
// current provider because detach and rebind happen atomically at commit.
func (m *Manager) validateServicePublicationLocked(r *Run) error {
	declared := r.owner.def.ProvidesServices
	if len(r.providedServices) != len(declared) {
		return fmt.Errorf("%w: plugin %s service declarations do not match publications", ErrConflict, r.ID())
	}
	for _, name := range declared {
		if len(r.providedServices[name]) == 0 {
			return fmt.Errorf("%w: plugin %s declared service %q was not provided", ErrConflict, r.ID(), name)
		}
	}
	for _, name := range declared {
		owner := m.services[name]
		if owner == nil || owner == r || owner.owner == r.owner {
			continue
		}
		if owner.owner.live != owner {
			continue
		}
		return &ServiceConflict{
			Service: name, ProviderID: owner.ID(), ProviderGeneration: owner.Generation,
			CandidateID: r.ID(), CandidateGeneration: r.Generation,
		}
	}
	return m.serviceCycleLocked(r.ID())
}

func callPrepare(ctx context.Context, prior *Run, prepare func(context.Context, *Run) (func(), func(context.Context, *Run) error, error)) (release func(), commit func(context.Context, *Run) error, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("plugin publication preparation panic")
		}
	}()
	release, commit, err = prepare(ctx, prior)
	if err == nil && commit == nil {
		err = ErrConflict
	}
	return release, commit, err
}

func callPublish(ctx context.Context, prior *Run, publish func(context.Context, *Run) error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("plugin publication panic")
		}
	}()
	return publish(ctx, prior)
}

func (m *Manager) finishCommitLocked(r *Run, unlock func()) error {
	s := r.owner
	var retired, pending []*Run
	s.preparing = nil
	if s.candidate == r {
		s.candidate = nil
	}
	m.detach(s, &retired, &pending)
	s.live = r
	for name := range r.providedServices {
		m.services[name] = r
	}
	if !r.held.Load() {
		r.active.Store(true)
		m.startRunLocked(r)
		m.notifyLocked()
	}
	m.mu.Unlock()
	if unlock != nil {
		unlock()
	}
	defer m.pending.Done()
	// Publication is irreversible. Never report a retired disposer failure as
	// a failed replacement: callers might repeat a committed operation. Each
	// retired generation reports its own cleanup diagnostic exactly once.
	_ = m.drainDetached(retired, pending)
	return nil
}
