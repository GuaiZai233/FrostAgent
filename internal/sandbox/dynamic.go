package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrSandboxDisabled is returned when sandbox functionality is not enabled.
var ErrSandboxDisabled = errors.New("sandbox is disabled")

// ErrSandboxDestinationChanged is returned when an operation bound to a destination
// would otherwise run against a different sandbox gateway or namespace.
var ErrSandboxDestinationChanged = errors.New("sandbox destination changed")

// BackendFactory creates a Backend from the given Config.
type BackendFactory func(Config) Backend

// ConfigManager manages atomic sandbox configuration snapshots.
// It guarantees that connection endpoint (BaseURL) and credentials (AuthToken)
// are applied together as atomic snapshots, eliminating mixed-configuration windows
// during gateway migrations or token rotations.
type ConfigManager struct {
	mu      sync.RWMutex
	current Config
	applier NetworkPolicyApplier

	syncMu  sync.Mutex // serializes SyncNetworkPolicy and guards applied
	applied map[gatewayKey]appliedPolicy
}

// NewConfigManager creates a new ConfigManager with the initial configuration.
func NewConfigManager(initial Config) *ConfigManager {
	return &ConfigManager{current: initial}
}

// Get returns the current configuration snapshot.
func (m *ConfigManager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.current
}

// ApplySnapshot atomically updates the full configuration snapshot.
// All fields (Enabled, BaseURL, AuthToken, SessionNamespace) are replaced at once.
func (m *ConfigManager) ApplySnapshot(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current = cfg
}

// SetEnabled updates only the Enabled flag without altering endpoint or credential settings.
func (m *ConfigManager) SetEnabled(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current.Enabled = enabled
}

// RefreshEnabled updates Enabled from an authoritative source while holding the
// manager lock, so concurrent Control Plane editors cannot publish stale values.
func (m *ConfigManager) RefreshEnabled(load func() bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current.Enabled = load()
}

// NetworkPolicyApplier pushes the network switch to the gateway described by cfg.
type NetworkPolicyApplier func(ctx context.Context, cfg Config, allow bool) error

type gatewayKey struct{ baseURL, owner string }

// appliedPolicy records what a gateway may have been told. allow is true when it
// may currently allow networking; confirmed is true once the gateway acknowledged
// exactly this state.
type appliedPolicy struct {
	authToken string
	allow     bool
	confirmed bool
}

// SetNetworkPolicyApplier registers the function that pushes the network switch
// to a gateway. It must be idempotent.
func (m *ConfigManager) SetNetworkPolicyApplier(apply NetworkPolicyApplier) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applier = apply
}

// SyncNetworkPolicy makes every gateway and ownership domain this manager has
// talked to match the switch. A gateway that may have been told to allow
// networking and is no longer the configured one (endpoint, token or owner
// changed, or the sandbox was unconfigured) is told to deny, so a combined
// change and disable still revokes the old workers. Allowing is recorded before
// it is sent, because a lost response may still have been applied; the record is
// dropped only after a deny is acknowledged. Failures are returned and retried by
// the next call. Gateways are only contacted once a token is configured.
func (m *ConfigManager) SyncNetworkPolicy(ctx context.Context) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	m.mu.RLock()
	cfg, apply := m.current, m.applier
	m.mu.RUnlock()
	if apply == nil {
		return nil
	}
	if m.applied == nil {
		m.applied = map[gatewayKey]appliedPolicy{}
	}
	current := gatewayKey{cfg.BaseURL, cfg.Owner()}
	configured := cfg.AuthToken != "" && cfg.BaseURL != ""
	// Network access is never allowed under the shared default owner; it is pushed
	// as denied and the misconfiguration is reported.
	var errs []error
	if cfg.AllowNetwork && cfg.SharedOwner() {
		cfg.AllowNetwork = false
		errs = append(errs, ErrSharedOwner)
	}

	for key, state := range m.applied {
		if (configured && key == current) || !state.allow {
			continue
		}
		old := cfg
		old.BaseURL, old.AuthToken, old.PolicyOwner = key.baseURL, state.authToken, key.owner
		state.confirmed = false
		m.applied[key] = state
		if err := apply(ctx, old, false); err != nil {
			errs = append(errs, fmt.Errorf("revoke on previous gateway %s: %w", key.baseURL, err))
			continue
		}
		m.applied[key] = appliedPolicy{authToken: state.authToken, confirmed: true}
	}

	if !configured {
		return errors.Join(errs...)
	}
	if state, ok := m.applied[current]; !ok || !state.confirmed || state.allow != cfg.AllowNetwork || state.authToken != cfg.AuthToken {
		if cfg.AllowNetwork {
			m.applied[current] = appliedPolicy{authToken: cfg.AuthToken, allow: true}
		} else if ok {
			// A lost deny reply can mean the gateway already blocked networking.
			// Keep tracking any possible allow, but never skip a subsequent restore.
			state.confirmed = false
			m.applied[current] = state
		}
		if err := apply(ctx, cfg, cfg.AllowNetwork); err != nil {
			errs = append(errs, err)
		} else {
			m.applied[current] = appliedPolicy{authToken: cfg.AuthToken, allow: cfg.AllowNetwork, confirmed: true}
		}
	}
	return errors.Join(errs...)
}

// RefreshAllowNetwork updates AllowNetwork from an authoritative source while
// holding the manager lock.
func (m *ConfigManager) RefreshAllowNetwork(load func() bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current.AllowNetwork = load()
}

// SetAllowNetwork updates only the AllowNetwork flag.
func (m *ConfigManager) SetAllowNetwork(allow bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current.AllowNetwork = allow
}

// DynamicBackend implements Backend with runtime-configurable sandbox support.
// Configuration is re-read on each operation, allowing the sandbox to be
// enabled or disabled via environment variables without restarting the process.
type DynamicBackend struct {
	loadConfig func() Config
	factory    BackendFactory
	mu         sync.Mutex
	backend    Backend
	lastConfig Config
}

// NewDynamicBackend creates a DynamicBackend that lazily creates and caches
// the underlying Backend based on the current configuration.
func NewDynamicBackend(loadConfig func() Config, factory BackendFactory) *DynamicBackend {
	return &DynamicBackend{
		loadConfig: loadConfig,
		factory:    factory,
	}
}

func (d *DynamicBackend) resolve(destination *sandboxDestination) (Backend, Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	cfg := d.loadConfig()
	if destination != nil && destinationOf(cfg) != *destination {
		return nil, Config{}, ErrSandboxDestinationChanged
	}
	if !cfg.Enabled {
		return nil, Config{}, ErrSandboxDisabled
	}
	if err := cfg.Validate(); err != nil {
		return nil, Config{}, fmt.Errorf("sandbox config invalid: %w", err)
	}

	if d.backend != nil && d.lastConfig == cfg {
		return d.backend, cfg, nil
	}

	backend := d.factory(cfg)
	if destination != nil {
		// A configuration update can complete while the client is being
		// constructed. Check before admitting an operation on that client.
		current := d.loadConfig()
		switch {
		case destinationOf(current) != *destination:
			return nil, Config{}, ErrSandboxDestinationChanged
		case !current.Enabled:
			return nil, Config{}, ErrSandboxDisabled
		case current != cfg:
			return nil, Config{}, errors.New("sandbox configuration changed while resolving backend")
		}
	}
	d.backend = backend
	d.lastConfig = cfg
	return backend, cfg, nil
}

// Exec executes a command in the sandbox, resolving the backend dynamically.
func (d *DynamicBackend) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	b, _, err := d.resolve(nil)
	if err != nil {
		return ExecResult{}, err
	}
	return b.Exec(ctx, req)
}

// Release releases a sandbox session, resolving the backend dynamically.
// If the sandbox is currently disabled, it performs best-effort cleanup on the
// previously cached backend (if any) rather than failing immediately.
func (d *DynamicBackend) Release(ctx context.Context, sessionID string) error {
	b, _, err := d.resolve(nil)
	if err != nil {
		if errors.Is(err, ErrSandboxDisabled) {
			d.mu.Lock()
			cached := d.backend
			d.mu.Unlock()
			if cached != nil {
				return cached.Release(ctx, sessionID)
			}
		}
		return err
	}
	return b.Release(ctx, sessionID)
}

// Health checks the sandbox runtime health, resolving the backend dynamically.
func (d *DynamicBackend) Health(ctx context.Context) error {
	b, _, err := d.resolve(nil)
	if err != nil {
		return err
	}
	return b.Health(ctx)
}

// BindDestination restricts a multi-step operation and any later release to the
// currently configured sandbox destination. Each call uses the current
// credentials for that destination. A fixed backend uses its own configuration.
func BindDestination(backend Backend) *DestinationBackend {
	switch b := backend.(type) {
	case nil:
		return nil
	case *DestinationBackend:
		return b
	case *DynamicBackend:
		if b == nil {
			return nil
		}
		return &DestinationBackend{dynamic: b, destination: destinationOf(b.loadConfig())}
	default:
		return &DestinationBackend{fixed: b}
	}
}

type sandboxDestination struct{ baseURL, namespace, owner string }

func destinationOf(cfg Config) sandboxDestination {
	return sandboxDestination{strings.TrimRight(cfg.BaseURL, "/"), cfg.SessionNamespace, cfg.Owner()}
}

// DestinationBackend performs sandbox operations at the destination captured by
// BindDestination, resolving the current credentials for each operation.
type DestinationBackend struct {
	fixed       Backend
	dynamic     *DynamicBackend
	destination sandboxDestination
}

// MatchesCurrentDestination reports whether the bound destination is still
// configured. Each operation checks again against the snapshot it actually uses.
func (d *DestinationBackend) MatchesCurrentDestination() bool {
	return d.dynamic == nil || d.destination == destinationOf(d.dynamic.loadConfig())
}

type gatewayRequestGuardKey struct{}

// GatewayRequestGuard returns the admission check for a destination-bound
// operation, or nil for an unbound operation. Gateway transports call it just
// before admitting each request, including after provisioning or lock waits.
func GatewayRequestGuard(ctx context.Context) func() error {
	check, _ := ctx.Value(gatewayRequestGuardKey{}).(func() error)
	return check
}

func (d *DestinationBackend) resolve(ctx context.Context) (Backend, context.Context, error) {
	if d.dynamic == nil {
		return d.fixed, ctx, nil
	}
	// Do not use the disabled fallback of the unbound Release method.
	b, cfg, err := d.dynamic.resolve(&d.destination)
	if err != nil {
		return nil, ctx, err
	}
	check := func() error {
		current := d.dynamic.loadConfig()
		switch {
		case destinationOf(current) != d.destination:
			return ErrSandboxDestinationChanged
		case !current.Enabled:
			return ErrSandboxDisabled
		case current.AuthToken != cfg.AuthToken:
			return errors.New("sandbox credentials changed before request")
		default:
			return nil
		}
	}
	return b, context.WithValue(ctx, gatewayRequestGuardKey{}, check), nil
}

func (d *DestinationBackend) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	b, ctx, err := d.resolve(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	return b.Exec(ctx, req)
}

func (d *DestinationBackend) Health(ctx context.Context) error {
	b, ctx, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	return b.Health(ctx)
}

func (d *DestinationBackend) Release(ctx context.Context, sessionID string) error {
	b, ctx, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.Release(ctx, sessionID)
}
