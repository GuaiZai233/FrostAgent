//go:build plugins

package pluginpoc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// Host capability contract for the controlled Phase 2 experiment.
//
// Go plugins and the TypeScript adapter call the same gate and narrow handler.
// A grant binds the exact artifact identity, instance, generation and one host
// request id. The handler only receives JSON text and a detached context that
// carries host-issued attribution, never raw host objects or caller values.
// This is an experimental, bounded seam, not a production capability API.

// CapabilityIdentity is the host-owned identity of one authorized generation.
type CapabilityIdentity struct {
	Instance       string
	PluginID       string
	ArtifactID     string
	ArtifactDigest string
	Generation     uint64
}

func (identity CapabilityIdentity) valid() bool {
	return validExtensionIdentityPart(identity.Instance) &&
		validExtensionIdentityPart(identity.PluginID) &&
		validExtensionIdentityPart(identity.ArtifactID) &&
		validExtensionIdentityPart(identity.ArtifactDigest) &&
		identity.Generation != 0
}

func (identity CapabilityIdentity) key() string {
	return identity.Instance + "\x00" + identity.PluginID
}

// CapabilityRequest is one narrow operation. Input and output are bounded JSON
// text; the capability implementation owns their inner shape.
type CapabilityRequest struct {
	Capability string
	Operation  string
	Input      string
}

// CapabilityScope is host-issued request attribution passed to the handler.
type CapabilityScope struct {
	Identity  CapabilityIdentity
	RequestID string
}

type capabilityScopeKey struct{}
type capabilityRequestIDKey struct{}

// CapabilityScopeFromContext returns the host-issued scope attached by the
// gate. The value is never guest-supplied.
func CapabilityScopeFromContext(ctx context.Context) (CapabilityScope, bool) {
	if ctx == nil {
		return CapabilityScope{}, false
	}
	scope, ok := ctx.Value(capabilityScopeKey{}).(CapabilityScope)
	return scope, ok
}

// WithCapabilityRequestID binds one host request id before a capability call.
// Host adapters pass host-generated ids only; guest payload fields are ignored.
func WithCapabilityRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, capabilityRequestIDKey{}, requestID)
}

// CapabilityHandler is the narrow host implementation behind the gate.
type CapabilityHandler interface {
	Call(ctx context.Context, request CapabilityRequest) (string, error)
}

// CapabilityReleaser is an optional lifecycle hook for a host handler that
// owns long-lived resources (for example an open HTTP stream) for one grant.
// The gate calls it asynchronously after the exact grant transitions to
// revoked, once in-flight call contexts have been canceled. It must not call
// back into plugin code or block revocation; separate generations have
// different identities so a stale release cannot close a successor's state.
type CapabilityReleaser interface {
	ReleaseCapability(identity CapabilityIdentity)
}

// CapabilityHandlerFunc adapts a function to CapabilityHandler.
type CapabilityHandlerFunc func(context.Context, CapabilityRequest) (string, error)

func (f CapabilityHandlerFunc) Call(ctx context.Context, request CapabilityRequest) (string, error) {
	return f(ctx, request)
}

// CapabilityGate issues explicit, revocable grants for one instance. Replacing
// a plugin generation or revoking an identity invalidates old access handles;
// cancellation never waits for an in-flight handler, and no gate lock is held
// while a handler or plugin executes.
type CapabilityGate struct {
	handler    CapabilityHandler
	mu         sync.Mutex
	active     map[string]*CapabilityAccess
	committing map[string]*CapabilityAccess
	highest    map[string]uint64
	sequence   uint64
}

func NewCapabilityGate(handler CapabilityHandler) *CapabilityGate {
	return &CapabilityGate{
		handler:    handler,
		active:     make(map[string]*CapabilityAccess),
		committing: make(map[string]*CapabilityAccess),
		highest:    make(map[string]uint64),
	}
}

// Stage validates and creates a grant for one identity without publishing it
// or revoking the currently active generation. The returned access stays
// unusable until Commit binds it to the committed Run. Aborted candidates call
// Revoke and leave the healthy generation untouched.
func (g *CapabilityGate) Stage(identity CapabilityIdentity, capabilities []string) (*CapabilityAccess, error) {
	if g == nil || g.handler == nil || !identity.valid() {
		return nil, ErrDenied
	}
	allowed := make(map[string]struct{}, len(capabilities))
	for _, capability := range capabilities {
		if !extensionCapabilityName.MatchString(capability) {
			return nil, ErrInvalid
		}
		if _, duplicate := allowed[capability]; duplicate {
			return nil, ErrInvalid
		}
		allowed[capability] = struct{}{}
	}
	key := identity.key()
	g.mu.Lock()
	if existing := g.active[key]; existing != nil && existing.identity == identity {
		g.mu.Unlock()
		return nil, ErrDenied
	}
	g.sequence++
	access := &CapabilityAccess{
		gate: g, identity: identity, allowed: allowed,
		prefix: fmt.Sprintf("%s/%s/%d/%d", identity.Instance, identity.PluginID, identity.Generation, g.sequence),
		calls:  make(map[uint64]context.CancelFunc),
		done:   make(chan struct{}),
	}
	g.mu.Unlock()
	return access, nil
}

// prepareCommit reserves a staged grant for publication without changing the
// active generation. Stale or revoked grants are rejected before a host
// publication callback can run, and a reservation keeps a concurrent same-key
// commit from racing the publication transaction.
func (g *CapabilityGate) prepareCommit(access *CapabilityAccess) error {
	if g == nil || access == nil || access.gate != g || !access.identity.valid() {
		return ErrDenied
	}
	key := access.identity.key()
	g.mu.Lock()
	access.mu.Lock()
	if access.revoked || access.installed || access.committing {
		access.mu.Unlock()
		g.mu.Unlock()
		return ErrDenied
	}
	if g.committing[key] != nil {
		access.mu.Unlock()
		g.mu.Unlock()
		return ErrDenied
	}
	stale := access.identity.Generation <= g.highest[key]
	if active := g.active[key]; active != nil && active.identity.Generation >= access.identity.Generation {
		stale = true
	}
	if stale {
		access.mu.Unlock()
		g.mu.Unlock()
		access.revoke()
		return ErrDenied
	}
	if g.committing == nil {
		g.committing = make(map[string]*CapabilityAccess)
	}
	access.committing = true
	g.committing[key] = access
	access.mu.Unlock()
	g.mu.Unlock()
	return nil
}

// abortCommit releases a reservation after a failed host publication without
// touching the previously active grant.
func (g *CapabilityGate) abortCommit(access *CapabilityAccess) {
	if g == nil || access == nil {
		return
	}
	key := access.identity.key()
	g.mu.Lock()
	access.mu.Lock()
	if access.committing {
		access.committing = false
		if g.committing[key] == access {
			delete(g.committing, key)
		}
	}
	access.mu.Unlock()
	g.mu.Unlock()
}

// finishCommit publishes a reserved grant and revokes the exact previous
// generation. Reserving first keeps a stale generation from replacing a newer
// one, including after the newer grant has been revoked.
func (g *CapabilityGate) finishCommit(access *CapabilityAccess) error {
	if g == nil || access == nil || access.gate != g {
		return ErrDenied
	}
	key := access.identity.key()
	g.mu.Lock()
	access.mu.Lock()
	if !access.committing || access.revoked || access.installed || g.committing[key] != access {
		access.mu.Unlock()
		g.mu.Unlock()
		return ErrDenied
	}
	if access.identity.Generation <= g.highest[key] {
		access.committing = false
		delete(g.committing, key)
		access.mu.Unlock()
		g.mu.Unlock()
		access.revoke()
		return ErrDenied
	}
	previous := g.active[key]
	if previous != nil && previous.identity.Generation >= access.identity.Generation {
		access.committing = false
		delete(g.committing, key)
		access.mu.Unlock()
		g.mu.Unlock()
		access.revoke()
		return ErrDenied
	}
	access.committing = false
	access.installed = true
	pendingRevoke := access.revokePending
	access.revokePending = false
	delete(g.committing, key)
	if g.highest == nil {
		g.highest = make(map[string]uint64)
	}
	g.highest[key] = access.identity.Generation
	g.active[key] = access
	access.mu.Unlock()
	g.mu.Unlock()
	if previous != nil && previous != access {
		previous.revoke()
	}
	if pendingRevoke {
		// A revocation raced the short reservation/publication window. Finish
		// the host publication and grant swap together, then immediately honor
		// the revocation; never leave a half-published host group behind.
		access.Revoke()
	}
	return nil
}

// Commit publishes a staged grant at the owning Run's commit point and revokes
// the previous generation of the same instance/plugin. It never waits for
// in-flight handlers. A revoked staged grant stays revoked, and a stale
// generation can never replace a newer one, even after that newer grant was
// revoked.
func (g *CapabilityGate) Commit(access *CapabilityAccess) {
	if g == nil || access == nil || access.gate != g {
		return
	}
	if err := g.prepareCommit(access); err != nil {
		return
	}
	_ = g.finishCommit(access)
}

// Issue stages and immediately commits one grant for callers that do not have
// a separate publication point.
func (g *CapabilityGate) Issue(identity CapabilityIdentity, capabilities []string) (*CapabilityAccess, error) {
	access, err := g.Stage(identity, capabilities)
	if err != nil {
		return nil, err
	}
	g.Commit(access)
	if !access.usable() {
		return nil, ErrDenied
	}
	return access, nil
}

// Revoke removes one exact live identity. A stale identity cannot revoke a
// newer generation. It returns whether a grant was removed.
func (g *CapabilityGate) Revoke(identity CapabilityIdentity) bool {
	if g == nil || !identity.valid() {
		return false
	}
	key := identity.key()
	g.mu.Lock()
	access := g.active[key]
	if access == nil || access.identity != identity {
		g.mu.Unlock()
		return false
	}
	delete(g.active, key)
	g.mu.Unlock()
	access.revoke()
	return true
}

func (g *CapabilityGate) remove(access *CapabilityAccess) {
	if g == nil || access == nil {
		return
	}
	key := access.identity.key()
	g.mu.Lock()
	access.mu.Lock()
	if access.committing {
		// Defer revocation until the short publication transaction finishes so
		// it cannot make finishCommit fail after host publication.
		access.revokePending = true
		access.mu.Unlock()
		g.mu.Unlock()
		return
	}
	if g.active[key] == access {
		delete(g.active, key)
	}
	access.mu.Unlock()
	g.mu.Unlock()
}

// CapabilityAccess is one bound grant handle. Old handles are permanently
// revoked on replacement, explicit revocation or generation shutdown.
type CapabilityAccess struct {
	gate     *CapabilityGate
	identity CapabilityIdentity
	prefix   string
	allowed  map[string]struct{}

	mu            sync.Mutex
	installed     bool
	revoked       bool
	committing    bool
	revokePending bool
	done          chan struct{}
	live          func() bool
	calls         map[uint64]context.CancelFunc
	nextCall      uint64
	nextRequest   uint64
}

func (a *CapabilityAccess) Identity() CapabilityIdentity {
	if a == nil {
		return CapabilityIdentity{}
	}
	return a.identity
}

// setLive binds an optional host liveness probe (for example an owning Run).
// A non-live or held generation remains unusable even before cleanup revokes it.
func (a *CapabilityAccess) setLive(live func() bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.live = live
	a.mu.Unlock()
}

func (a *CapabilityAccess) usable() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	ok := a.gate != nil && a.installed && !a.revoked && !a.revokePending
	live := a.live
	a.mu.Unlock()
	return ok && (live == nil || live())
}

func (a *CapabilityAccess) doneChannel() <-chan struct{} {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done
}

func (a *CapabilityAccess) revokedState() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.revoked
}

// Revoke invalidates this handle and cancels any in-flight handler contexts
// without waiting for the handlers to return.
func (a *CapabilityAccess) Revoke() {
	if a == nil {
		return
	}
	a.revoke()
	a.gate.remove(a)
}

func (a *CapabilityAccess) revoke() {
	if a == nil {
		return
	}
	var cancels []context.CancelFunc
	transitioned := false
	a.mu.Lock()
	if !a.revoked {
		if a.committing {
			a.revokePending = true
			a.mu.Unlock()
			return
		}
		a.revoked = true
		// An unpublished candidate never owned resources. Two staged grants
		// can share an identity, but only the committed one can release it.
		transitioned = a.installed
		if a.done != nil {
			close(a.done)
		}
		for _, cancel := range a.calls {
			cancels = append(cancels, cancel)
		}
		clear(a.calls)
	}
	a.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if transitioned && a.gate != nil {
		if releaser, ok := a.gate.handler.(CapabilityReleaser); ok {
			identity := a.identity
			go func() {
				defer func() { _ = recover() }()
				releaser.ReleaseCapability(identity)
			}()
		}
	}
}

// Call marshals input as JSON and unmarshals the JSON output. Go plugins use
// this helper; the TypeScript adapter reaches the identical CallRaw path.
func (a *CapabilityAccess) Call(ctx context.Context, capability, operation string, input any) (any, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, ErrInvalid
	}
	output, err := a.CallRaw(ctx, capability, operation, string(raw))
	if err != nil {
		return nil, err
	}
	var value any
	if json.Unmarshal([]byte(output), &value) != nil {
		return nil, ErrRuntime
	}
	return value, nil
}

// CallRaw invokes one granted capability. Authorization is checked before and
// after the handler, including synchronous cancellation/revocation checks so a
// handler ignoring cancellation still cannot deliver a late result.
func (a *CapabilityAccess) CallRaw(ctx context.Context, capability, operation, input string) (output string, err error) {
	if a == nil || a.gate == nil || a.gate.handler == nil {
		return "", ErrDenied
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !extensionCapabilityName.MatchString(capability) || !extensionOperationName.MatchString(operation) {
		return "", ErrInvalid
	}
	if len(input) > maxText {
		return "", ErrQuota
	}
	if !json.Valid([]byte(input)) {
		return "", ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	requestID, _ := ctx.Value(capabilityRequestIDKey{}).(string)
	if requestID != "" && !validRequestID(requestID) {
		return "", ErrInvalid
	}
	a.mu.Lock()
	if a.revoked || a.revokePending || !a.installed {
		a.mu.Unlock()
		return "", ErrDenied
	}
	if a.live != nil && !a.live() {
		a.mu.Unlock()
		return "", ErrDenied
	}
	if _, ok := a.allowed[capability]; !ok {
		a.mu.Unlock()
		return "", ErrDenied
	}
	a.nextRequest++
	if requestID == "" {
		requestID = fmt.Sprintf("%s/%d", a.prefix, a.nextRequest)
	}
	a.nextCall++
	callID := a.nextCall
	callCtx, cancel := detachedCallContext(ctx)
	scopeCtx := context.WithValue(callCtx, capabilityScopeKey{}, CapabilityScope{Identity: a.identity, RequestID: requestID})
	a.calls[callID] = cancel
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		delete(a.calls, callID)
		a.mu.Unlock()
		cancel()
		if recover() != nil {
			output, err = "", ErrRuntime
		}
	}()

	request := CapabilityRequest{Capability: capability, Operation: operation, Input: input}
	func() {
		defer func() {
			if recover() != nil {
				output, err = "", ErrRuntime
			}
		}()
		output, err = a.gate.handler.Call(scopeCtx, request)
	}()

	a.mu.Lock()
	revoked := a.revoked
	live := a.live
	a.mu.Unlock()
	if revoked || (live != nil && !live()) {
		return "", ErrDenied
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil {
		return "", capabilityError(err)
	}
	if callCtx.Err() != nil {
		if scopeCtx.Err() == context.DeadlineExceeded {
			return "", context.DeadlineExceeded
		}
		return "", context.Canceled
	}
	if len(output) > maxText {
		return "", ErrQuota
	}
	if !json.Valid([]byte(output)) {
		return "", ErrRuntime
	}
	return output, nil
}

func capabilityError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrDenied):
		return ErrDenied
	case errors.Is(err, ErrQuota):
		return ErrQuota
	case errors.Is(err, ErrInvalid):
		return ErrInvalid
	default:
		return ErrRuntime
	}
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) < 0
}

// detachedCallContext keeps cancellation and deadline while discarding every
// caller context value. Capability handlers and guest adapters receive only
// host-issued scope, never private caller values.
func detachedCallContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	var ctx context.Context
	var cancel context.CancelFunc
	deadline, hasDeadline := parent.Deadline()
	if hasDeadline {
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	var stop func() bool
	if parent.Done() != nil {
		stop = context.AfterFunc(parent, func() {
			if parent.Err() == context.DeadlineExceeded && hasDeadline {
				return
			}
			cancel()
		})
	}
	if parent.Err() != nil {
		cancel()
	}
	ctx = pluginlife.CarryCallPathMarkers(ctx, parent)
	return ctx, func() {
		if stop != nil {
			stop()
		}
		cancel()
	}
}
