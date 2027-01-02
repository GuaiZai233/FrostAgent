package toolruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

var ErrUnavailable = errors.New("tool unavailable for this request")

// BuiltinDiagnostic lets a native availability check preserve a legacy text
// result for an already advertised call. It grants neither execution nor
// delivery, and is not a rejection message for unadvertised calls.
type BuiltinDiagnostic string

func (d BuiltinDiagnostic) Error() string { return string(d) }
func (d BuiltinDiagnostic) Unwrap() error { return ErrUnavailable }

// Policy applies request-specific restrictions in addition to the mandatory
// registration checks. A later grant cannot add a tool to an existing snapshot.
type Policy func(ctx context.Context, name string) bool

type requestKey struct{}

type Snapshot struct {
	registry   *Registry
	rejected   map[string]error
	entries    map[string]*entry
	allow      Policy
	bound      Policy
	requestErr func() error
}

// Snapshot returns a request-private catalog and a matching context. Derive
// dispatch contexts from it; a sibling request cannot spend this authority.
func (r *Registry) Snapshot(ctx context.Context, allow Policy) (context.Context, *Snapshot) {
	var bound Policy
	if r.bindRequest != nil {
		bound = r.bindRequest(ctx)
		if bound == nil {
			bound = func(context.Context, string) bool { return false }
		}
	}
	for {
		r.mu.RLock()
		version, entries := r.replacements, maps.Clone(r.entries)
		r.mu.RUnlock()
		s := &Snapshot{registry: r, entries: entries, allow: allow, bound: bound, requestErr: ctx.Err}
		s.filter(ctx)
		// Checks cannot run under the registry lock. A replacement during
		// filtering may have retired only some already cloned siblings.
		r.mu.RLock()
		stable := version == r.replacements
		r.mu.RUnlock()
		if stable || ctx.Err() != nil {
			return context.WithValue(ctx, requestKey{}, s), s
		}
	}
}

func (s *Snapshot) filter(ctx context.Context) {
	entries, allow := s.entries, s.allow
	for name, e := range entries {
		if ctx.Err() != nil || (s.bound != nil && !s.bound(ctx, name)) || (allow != nil && !allow(ctx, name)) {
			delete(entries, name)
			continue
		}
		// Ordinary extensions may supply an independent model catalog filter.
		// When provided it alone decides discovery for that request, so hiding
		// or showing a tool is independent of execution authorization and the
		// instance switch. Invocation.check still revalidates at execution.
		if e.owner.Source == Extension && e.modelVisible != nil {
			if !e.modelVisible(ctx) {
				delete(entries, name)
			}
			continue
		}
		// Catalog visibility was captured for all siblings together. Reading
		// live revisions here would splice two catalogs during a refresh.
		// Invocation.check still revalidates every entry at execution time.
		if e.catalogVisible {
			continue
		}
		if err := e.check(ctx); err != nil {
			if e.owner.Source == Builtin && !errors.Is(err, ErrUnavailable) {
				if s.rejected == nil {
					s.rejected = make(map[string]error)
				}
				s.rejected[name] = err
			}
			delete(entries, name)
		}
	}
}

// Rejection returns an inert host diagnosis, never an executor or grant.
func (s *Snapshot) Rejection(name string) error { return s.rejected[name] }

func (s *Snapshot) Has(name string) bool { return s != nil && s.entries[name] != nil }

// Source reports the registration source captured by this request snapshot.
func (s *Snapshot) Source(name string) (Source, bool) {
	if !s.Has(name) {
		return "", false
	}
	return s.entries[name].owner.Source, true
}

// Tools returns fresh model-facing definitions. UseNumber preserves schema
// integers beyond the float64 range, including enum and default literals.
func (s *Snapshot) Tools() []core.Tool {
	var tools []core.Tool
	for _, name := range slices.Sorted(maps.Keys(s.entries)) {
		e := s.entries[name]
		d := core.Tool{Name: name, Description: e.description}
		dec := json.NewDecoder(bytes.NewReader(e.schema))
		dec.UseNumber()
		if err := dec.Decode(&d.Parameters); err != nil {
			panic("invalid registered tool schema")
		}
		tools = append(tools, d)
	}
	return tools
}

// Invocation binds one exact call to the registration advertised for it. It
// contains no reusable authority derived from the model's tool-call ID.
type Invocation struct {
	snapshot *Snapshot
	entry    *entry
	call     core.ToolCall
	started  atomic.Bool
	pending  atomic.Bool
	sticker  atomic.Pointer[stagedSticker]
}

func (s *Snapshot) Bind(call core.ToolCall) (*Invocation, bool) {
	if !s.Has(call.Function.Name) {
		return nil, false
	}
	return &Invocation{snapshot: s, entry: s.entries[call.Function.Name], call: call}, true
}

// Available rechecks a batch member without consuming the invocation.
func (s *Snapshot) Available(ctx context.Context, name string) bool {
	if !s.Has(name) {
		return false
	}
	i := Invocation{snapshot: s, entry: s.entries[name]}
	return i.check(ctx) == nil
}

func (i *Invocation) check(ctx context.Context) error {
	s, e := i.snapshot, i.entry
	if s == nil || ctx.Value(requestKey{}) != s {
		return ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (s.bound != nil && !s.bound(ctx, e.name)) || (s.allow != nil && !s.allow(ctx, e.name)) {
		return ErrUnavailable
	}
	checkErr := e.check(ctx)
	// Preserve failures as-is. A native diagnosis may become a text result,
	// so it still needs a current registration and an uncanceled request.
	if _, diagnostic := checkErr.(BuiltinDiagnostic); checkErr != nil && !diagnostic {
		return checkErr
	}
	// A registration check can block while the original request is revoked.
	if s.bound != nil && !s.bound(ctx, e.name) {
		return ErrUnavailable
	}
	// Check identity last: policy callbacks may block or even revoke the handle.
	// Pointer equality pins the registration ID, owner and generation together.
	r := s.registry
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.entries[e.name] != e {
		return ErrUnavailable
	}
	if err := s.requestErr(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return checkErr
}

// Execute is the dispatcher. Call inside the execution worker, after any
// archive writes and resource waits. No registry lock spans an executor or RPC.
func (i *Invocation) Execute(ctx context.Context) (core.ToolExecutionResult, error) {
	return i.ExecuteWhen(ctx, nil)
}

// ExecuteWhen marks the start of a subagent call only after final admission.
func (i *Invocation) ExecuteWhen(ctx context.Context, start func() error) (core.ToolExecutionResult, error) {
	return i.execute(ctx, start, nil, nil)
}

// ExecutionObserver is a trusted, nonblocking host emitter, not a listener or
// policy callback. It never sees request authority, arguments or results.
type ExecutionObserver interface {
	StartTool(external bool) func(returnedError bool)
}

func (i *Invocation) ExecuteObserved(ctx context.Context, observer ExecutionObserver) (core.ToolExecutionResult, error) {
	return i.execute(ctx, nil, observer, nil)
}

// ExecuteGuarded checks the caller's authority after potentially blocking
// availability checks, before observation or execution. The guard runs unlocked.
func (i *Invocation) ExecuteGuarded(ctx context.Context, observer ExecutionObserver, guard func() error) (core.ToolExecutionResult, error) {
	return i.execute(ctx, nil, observer, guard)
}

func (i *Invocation) execute(ctx context.Context, start func() error, observer ExecutionObserver, guard func() error) (core.ToolExecutionResult, error) {
	if !i.started.CompareAndSwap(false, true) {
		return core.ToolExecutionResult{}, ErrUnavailable
	}
	if err := i.check(ctx); err != nil {
		if message, ok := err.(BuiltinDiagnostic); ok && i.entry.owner.Source == Builtin && start == nil {
			return core.ToolExecutionResult{Content: string(message)}, nil
		}
		return core.ToolExecutionResult{}, err
	}
	if start != nil {
		if err := start(); err != nil {
			return core.ToolExecutionResult{}, err
		}
		if err := i.check(ctx); err != nil {
			return core.ToolExecutionResult{}, err
		}
	}
	if guard != nil {
		if err := guard(); err != nil {
			return core.ToolExecutionResult{}, err
		}
		if err := i.CheckCurrent(ctx); err != nil {
			return core.ToolExecutionResult{}, err
		}
	}
	// Admission is final. Keep completion on this worker even when a canceled
	// foreground turn has stopped waiting for the executor. Preserve the outer
	// host's panic recovery and report an abnormal exit as an error.
	failed := true
	if observer != nil {
		complete := observer.StartTool(i.entry.owner.Source != Builtin)
		defer func() { complete(failed) }()
	}
	var call *pluginCall
	if i.entry.owner.Source == Plugin || i.entry.owner.Source == Extension {
		call = &pluginCall{invocation: i}
		defer call.finished.Store(true)
		ctx = context.WithValue(ctx, pluginCallKey{}, call)
	}
	result, err := i.entry.execute(ctx, i.call)
	if call != nil {
		call.finished.Store(true)
	}
	// A request may retire while an executor is waiting for a response. Do
	// not retain a result or arm a delivery on behalf of a retired caller.
	if bound := i.snapshot.bound; bound != nil && !bound(ctx, i.entry.name) {
		return core.ToolExecutionResult{}, ErrUnavailable
	}
	failed = err != nil
	if call != nil {
		if staged := call.sticker.Swap(&closedStage); err == nil && staged != nil {
			i.sticker.Store(staged)
			i.pending.Store(true)
		}
	}
	if i.entry.owner.Source != Builtin {
		// External results are always data. Even an authorized delivery comes
		// from the distinct host-only capability, never from these fields.
		result = core.ToolExecutionResult{Content: result.Content, RawResult: result.RawResult, HistoryRestricted: result.HistoryRestricted}
	} else if err == nil && (result.MessagePayload != "" || result.PlatformActionPayload != "") {
		i.pending.Store(true)
	}
	return result, err
}

type pluginCallKey struct{}
type pluginCall struct {
	invocation *Invocation
	finished   atomic.Bool
	sticker    atomic.Pointer[stagedSticker]
}

// CheckPluginCall revalidates the actual executing legacy plugin, including
// the original request policy. A handle or model-provided call ID alone is inert.
func (h Handle) CheckPluginCall(ctx context.Context) error {
	return h.checkCall(ctx, Plugin)
}

// CheckExtensionCall revalidates the actual executing ordinary extension tool.
// The adapter uses its own grant/scope check in addition to host request policy.
func (h Handle) CheckExtensionCall(ctx context.Context) error {
	return h.checkCall(ctx, Extension)
}

func (h Handle) checkCall(ctx context.Context, source Source) error {
	call, _ := ctx.Value(pluginCallKey{}).(*pluginCall)
	if call == nil || call.finished.Load() {
		return ErrUnavailable
	}
	i := call.invocation
	if i.snapshot.registry != h.registry || i.entry.id != h.id || i.entry.name != h.name || i.entry.owner.Source != source {
		return ErrUnavailable
	}
	if err := i.check(ctx); err != nil {
		return err
	}
	if call.finished.Load() {
		return ErrUnavailable
	}
	return nil
}

// AdmitDelivery consumes the one pending delivery attempt. Invoke immediately
// before the host hook, after output inspection. A rejection is not retryable.
func (i *Invocation) AdmitDelivery(ctx context.Context, paired ...*Invocation) error {
	if i.StagedMessage() != "" || slices.ContainsFunc(paired, func(other *Invocation) bool { return other.StagedMessage() != "" }) {
		return ErrUnavailable
	}
	return i.admit(ctx, paired)
}

func (i *Invocation) admit(ctx context.Context, paired []*Invocation) error {
	if !i.pending.CompareAndSwap(true, false) {
		return ErrUnavailable
	}
	for _, other := range paired {
		if other.snapshot != i.snapshot || !other.pending.CompareAndSwap(true, false) {
			return ErrUnavailable
		}
	}
	return i.checkDelivery(ctx, paired)
}

func (i *Invocation) checkDelivery(ctx context.Context, paired []*Invocation) error {
	if err := i.check(ctx); err != nil {
		return err
	}
	if len(paired) == 0 {
		return nil
	}
	for _, other := range paired {
		if err := other.check(ctx); err != nil {
			return err
		}
	}
	return i.CheckCurrent(ctx, paired...)
}

// CheckCurrent confirms registration identities after an unlocked caller check.
// It cannot grant execution or delivery and does not repeat policy callbacks.
func (i *Invocation) CheckCurrent(ctx context.Context, paired ...*Invocation) error {
	if i.snapshot == nil || ctx.Value(requestKey{}) != i.snapshot {
		return ErrUnavailable
	}
	r := i.snapshot.registry
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.entries[i.entry.name] != i.entry {
		return ErrUnavailable
	}
	for _, other := range paired {
		if other == nil || other.snapshot != i.snapshot || r.entries[other.entry.name] != other.entry {
			return ErrUnavailable
		}
	}
	if err := i.snapshot.requestErr(); err != nil {
		return err
	}
	return ctx.Err()
}
