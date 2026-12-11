package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrSandboxDisabled is returned when sandbox functionality is not enabled.
var ErrSandboxDisabled = errors.New("sandbox is disabled")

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

func (d *DynamicBackend) resolve() (Backend, error) {
	cfg := d.loadConfig()
	if !cfg.Enabled {
		return nil, ErrSandboxDisabled
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("sandbox config invalid: %w", err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.backend != nil && d.lastConfig == cfg {
		return d.backend, nil
	}

	d.backend = d.factory(cfg)
	d.lastConfig = cfg
	return d.backend, nil
}

// Exec executes a command in the sandbox, resolving the backend dynamically.
func (d *DynamicBackend) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	b, err := d.resolve()
	if err != nil {
		return ExecResult{}, err
	}
	return b.Exec(ctx, req)
}

// Release releases a sandbox session, resolving the backend dynamically.
// If the sandbox is currently disabled, it performs best-effort cleanup on the
// previously cached backend (if any) rather than failing immediately.
func (d *DynamicBackend) Release(ctx context.Context, sessionID string) error {
	b, err := d.resolve()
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
	b, err := d.resolve()
	if err != nil {
		return err
	}
	return b.Health(ctx)
}
