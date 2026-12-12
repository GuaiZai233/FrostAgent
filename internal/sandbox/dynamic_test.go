package sandbox

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type stubBackend struct {
	execFunc    func(ctx context.Context, req ExecRequest) (ExecResult, error)
	releaseFunc func(ctx context.Context, sessionID string) error
	healthFunc  func(ctx context.Context) error
}

func (s *stubBackend) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if s.execFunc != nil {
		return s.execFunc(ctx, req)
	}
	code := 0
	return ExecResult{ExitCode: &code, Duration: time.Millisecond}, nil
}

func (s *stubBackend) Release(ctx context.Context, sessionID string) error {
	if s.releaseFunc != nil {
		return s.releaseFunc(ctx, sessionID)
	}
	return nil
}

func (s *stubBackend) Health(ctx context.Context) error {
	if s.healthFunc != nil {
		return s.healthFunc(ctx)
	}
	return nil
}

func validTestConfig() Config {
	return Config{
		Enabled:          true,
		BaseURL:          "http://127.0.0.1:3874",
		AuthToken:        "test-token",
		SessionNamespace: "test",
		ClientTimeout:    135 * time.Second,
	}
}

func TestBoundSandboxReleaseUsesCurrentCredentialsOnly(t *testing.T) {
	cfg := validTestConfig()
	manager := NewConfigManager(cfg)
	var releases []string
	dynamic := NewDynamicBackend(manager.Get, func(cfg Config) Backend {
		return &stubBackend{releaseFunc: func(context.Context, string) error {
			releases = append(releases, cfg.AuthToken)
			return nil
		}}
	})
	ctx := t.Context()
	bound := BindDestination(dynamic)
	if err := bound.Health(ctx); err != nil {
		t.Fatal(err)
	}

	cfg.Enabled = false
	manager.ApplySnapshot(cfg)
	if err := bound.Release(ctx, "fixture"); !errors.Is(err, ErrSandboxDisabled) {
		t.Fatalf("release while disabled = %v, want ErrSandboxDisabled", err)
	}
	if len(releases) != 0 {
		t.Fatal("bound release contacted the cached backend while disabled")
	}

	cfg.Enabled = true
	cfg.AuthToken = "rotated-fixture-token"
	manager.ApplySnapshot(cfg)
	if err := bound.Release(ctx, "fixture"); err != nil {
		t.Fatal(err)
	}
	if len(releases) != 1 || releases[0] != cfg.AuthToken {
		t.Fatal("bound release did not use the rotated credential")
	}
}

func TestBoundSandboxReleaseRejectsRetirementDuringResolution(t *testing.T) {
	cfg := validTestConfig()
	manager := NewConfigManager(cfg)
	factoryStarted, factoryFinish := make(chan struct{}), make(chan struct{})
	var released bool
	dynamic := NewDynamicBackend(manager.Get, func(Config) Backend {
		close(factoryStarted)
		<-factoryFinish
		return &stubBackend{releaseFunc: func(context.Context, string) error {
			released = true
			return nil
		}}
	})
	bound := BindDestination(dynamic)
	result := make(chan error, 1)
	go func() { result <- bound.Release(t.Context(), "fixture") }()
	<-factoryStarted
	cfg.BaseURL = "https://replacement.invalid"
	cfg.AuthToken = "replacement-fixture-token"
	cfg.Enabled = false
	manager.ApplySnapshot(cfg)
	close(factoryFinish)

	if err := <-result; !errors.Is(err, ErrSandboxDestinationChanged) {
		t.Fatalf("release during gateway retirement = %v, want ErrSandboxDestinationChanged", err)
	}
	if released {
		t.Fatal("release contacted a retired gateway")
	}
}

func TestBoundSandboxOperationsRejectDestinationChange(t *testing.T) {
	cfg := validTestConfig()
	manager := NewConfigManager(cfg)
	var resolutions int
	dynamic := NewDynamicBackend(manager.Get, func(cfg Config) Backend {
		resolutions++
		return &stubBackend{}
	})
	ctx := t.Context()
	bound := BindDestination(dynamic)
	if err := bound.Health(ctx); err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL = "https://replacement.invalid"
	manager.ApplySnapshot(cfg)
	if _, err := bound.Exec(ctx, ExecRequest{SessionID: "fixture"}); !errors.Is(err, ErrSandboxDestinationChanged) {
		t.Fatalf("exec after destination change = %v, want ErrSandboxDestinationChanged", err)
	}
	if err := bound.Health(ctx); !errors.Is(err, ErrSandboxDestinationChanged) {
		t.Fatalf("health after destination change = %v, want ErrSandboxDestinationChanged", err)
	}
	if resolutions != 1 {
		t.Fatalf("bound operation resolved a different backend: %d resolutions", resolutions)
	}
}

func TestDynamicBackend_DisabledReturnsError(t *testing.T) {
	db := NewDynamicBackend(
		func() Config { return Config{Enabled: false} },
		func(cfg Config) Backend {
			t.Fatal("factory must not be called when disabled")
			return nil
		},
	)

	_, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo hi"})
	if !errors.Is(err, ErrSandboxDisabled) {
		t.Fatalf("Exec: want ErrSandboxDisabled, got %v", err)
	}

	if err := db.Health(context.Background()); !errors.Is(err, ErrSandboxDisabled) {
		t.Fatalf("Health: want ErrSandboxDisabled, got %v", err)
	}

	if err := db.Release(context.Background(), "s1"); !errors.Is(err, ErrSandboxDisabled) {
		t.Fatalf("Release: want ErrSandboxDisabled, got %v", err)
	}
}

func TestDynamicBackend_InvalidConfigReturnsError(t *testing.T) {
	cfg := Config{
		Enabled:          true,
		BaseURL:          "http://127.0.0.1:3874",
		AuthToken:        "",
		SessionNamespace: "test",
	}
	db := NewDynamicBackend(
		func() Config { return cfg },
		func(c Config) Backend {
			t.Fatal("factory must not be called with invalid config")
			return nil
		},
	)

	_, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"})
	if err == nil {
		t.Fatal("expected error for invalid config")
	}
	if errors.Is(err, ErrSandboxDisabled) {
		t.Fatal("should not be ErrSandboxDisabled for invalid config")
	}
}

func TestDynamicBackend_DelegatesWhenEnabled(t *testing.T) {
	var called atomic.Bool
	stub := &stubBackend{
		execFunc: func(_ context.Context, req ExecRequest) (ExecResult, error) {
			called.Store(true)
			code := 0
			return ExecResult{Stdout: "ok", ExitCode: &code, Duration: time.Millisecond}, nil
		},
	}

	db := NewDynamicBackend(
		func() Config { return validTestConfig() },
		func(cfg Config) Backend { return stub },
	)

	result, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called.Load() {
		t.Fatal("stub backend was not called")
	}
	if result.Stdout != "ok" {
		t.Fatalf("got stdout %q, want %q", result.Stdout, "ok")
	}
}

func TestDynamicBackend_CachesBackend(t *testing.T) {
	var factoryCalls atomic.Int32
	stub := &stubBackend{}

	db := NewDynamicBackend(
		func() Config { return validTestConfig() },
		func(cfg Config) Backend {
			factoryCalls.Add(1)
			return stub
		},
	)

	for range 5 {
		if _, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"}); err != nil {
			t.Fatal(err)
		}
	}

	if n := factoryCalls.Load(); n != 1 {
		t.Fatalf("factory called %d times, want 1", n)
	}
}

func TestDynamicBackend_RecreatesOnConfigChange(t *testing.T) {
	var factoryCalls atomic.Int32
	stub := &stubBackend{}

	cfgA := validTestConfig()
	cfgB := validTestConfig()
	cfgB.BaseURL = "http://127.0.0.1:9999"

	current := cfgA
	db := NewDynamicBackend(
		func() Config { return current },
		func(cfg Config) Backend {
			factoryCalls.Add(1)
			return stub
		},
	)

	if _, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"}); err != nil {
		t.Fatal(err)
	}
	if n := factoryCalls.Load(); n != 1 {
		t.Fatalf("after first call: factory called %d times, want 1", n)
	}

	current = cfgB
	if _, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"}); err != nil {
		t.Fatal(err)
	}
	if n := factoryCalls.Load(); n != 2 {
		t.Fatalf("after config change: factory called %d times, want 2", n)
	}
}

func TestDynamicBackend_EnableAfterDisabled(t *testing.T) {
	stub := &stubBackend{}
	enabled := false

	db := NewDynamicBackend(
		func() Config {
			if enabled {
				return validTestConfig()
			}
			return Config{Enabled: false}
		},
		func(cfg Config) Backend { return stub },
	)

	_, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"})
	if !errors.Is(err, ErrSandboxDisabled) {
		t.Fatalf("want ErrSandboxDisabled, got %v", err)
	}

	enabled = true
	result, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"})
	if err != nil {
		t.Fatalf("after enable: unexpected error: %v", err)
	}
	if result.ExitCode == nil {
		t.Fatal("after enable: ExitCode is nil")
	}
}

func TestDynamicBackend_HealthDelegates(t *testing.T) {
	var called atomic.Bool
	stub := &stubBackend{
		healthFunc: func(_ context.Context) error {
			called.Store(true)
			return nil
		},
	}

	db := NewDynamicBackend(
		func() Config { return validTestConfig() },
		func(cfg Config) Backend { return stub },
	)

	if err := db.Health(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called.Load() {
		t.Fatal("health was not delegated to stub")
	}
}

func TestDynamicBackend_ReleaseDelegates(t *testing.T) {
	var called atomic.Bool
	stub := &stubBackend{
		releaseFunc: func(_ context.Context, sessionID string) error {
			called.Store(true)
			if sessionID != "s1" {
				t.Fatalf("got sessionID %q, want %q", sessionID, "s1")
			}
			return nil
		},
	}

	db := NewDynamicBackend(
		func() Config { return validTestConfig() },
		func(cfg Config) Backend { return stub },
	)

	if err := db.Release(context.Background(), "s1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called.Load() {
		t.Fatal("release was not delegated to stub")
	}
}

func TestDynamicBackend_ReleaseCachedWhenDisabledAtRuntime(t *testing.T) {
	var releasedID string
	var releaseCalled atomic.Bool
	stub := &stubBackend{
		releaseFunc: func(_ context.Context, sessionID string) error {
			releaseCalled.Store(true)
			releasedID = sessionID
			return nil
		},
	}

	enabled := true
	db := NewDynamicBackend(
		func() Config {
			if enabled {
				return validTestConfig()
			}
			return Config{Enabled: false}
		},
		func(cfg Config) Backend { return stub },
	)

	// 1. 在启用状态下执行一次操作，使 backend 被缓存
	if _, err := db.Exec(context.Background(), ExecRequest{SessionID: "s1", Command: "echo"}); err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	// 2. 运行时动态禁用沙箱
	enabled = false

	// 3. 验证 Release 能够通过缓存的 backend 执行释放，而不是直接抛出 ErrSandboxDisabled
	if err := db.Release(context.Background(), "mock:session:123"); err != nil {
		t.Fatalf("运行时禁用沙箱后 Release 失败: %v", err)
	}
	if !releaseCalled.Load() {
		t.Fatal("未调用缓存 backend 的 Release 方法")
	}
	if releasedID != "mock:session:123" {
		t.Fatalf("释放的 sessionID 不匹配: want mock:session:123, got %s", releasedID)
	}
}

func TestConfigManager_LifecycleAndConcurrency(t *testing.T) {
	initial := validTestConfig()
	initial.Enabled = false
	mgr := NewConfigManager(initial)

	// Initial state
	if mgr.Get().Enabled {
		t.Fatal("expected initially disabled")
	}

	// SetEnabled
	mgr.SetEnabled(true)
	if !mgr.Get().Enabled {
		t.Fatal("expected enabled after SetEnabled(true)")
	}

	// ApplySnapshot replaces everything atomically
	newCfg := Config{
		Enabled:          true,
		BaseURL:          "http://127.0.0.1:9999",
		AuthToken:        "new-secret",
		SessionNamespace: "new-ns",
		ClientTimeout:    100 * time.Second,
	}
	mgr.ApplySnapshot(newCfg)
	got := mgr.Get()
	if got.BaseURL != "http://127.0.0.1:9999" || got.AuthToken != "new-secret" || got.SessionNamespace != "new-ns" {
		t.Fatalf("unexpected config snapshot: %+v", got)
	}

	// Concurrent reads and writes
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			if i%2 == 0 {
				mgr.SetEnabled(true)
			} else {
				mgr.SetEnabled(false)
			}
		}
	}()

	for range 100 {
		_ = mgr.Get()
	}
	<-done
}

func TestLoadConfigFromMap(t *testing.T) {
	// Empty map uses defaults
	emptyCfg := LoadConfigFromMap(map[string]string{})
	if emptyCfg.Enabled {
		t.Error("expected default Enabled=false")
	}
	if emptyCfg.BaseURL != DefaultBaseURL {
		t.Errorf("expected default BaseURL %s, got %s", DefaultBaseURL, emptyCfg.BaseURL)
	}
	if emptyCfg.SessionNamespace != DefaultSessionNamespace {
		t.Errorf("expected default SessionNamespace %s, got %s", DefaultSessionNamespace, emptyCfg.SessionNamespace)
	}

	// Populated map
	m := map[string]string{
		"SANDBOX_ENABLED":           "true",
		"SANDBOX_BASE_URL":          "https://sandbox.corp.net",
		"SANDBOX_AUTH_TOKEN":        "tok-12345",
		"SANDBOX_SESSION_NAMESPACE": "corp-ns",
	}
	cfg := LoadConfigFromMap(m)
	if !cfg.Enabled {
		t.Error("expected Enabled=true")
	}
	if cfg.BaseURL != "https://sandbox.corp.net" {
		t.Errorf("got BaseURL %s, want https://sandbox.corp.net", cfg.BaseURL)
	}
	if cfg.AuthToken != "tok-12345" {
		t.Errorf("got AuthToken %s, want tok-12345", cfg.AuthToken)
	}
	if cfg.SessionNamespace != "corp-ns" {
		t.Errorf("got SessionNamespace %s, want corp-ns", cfg.SessionNamespace)
	}
}

func TestConfigManagerAllowNetworkIsIndependentOfEnabled(t *testing.T) {
	m := NewConfigManager(Config{Enabled: true})
	m.SetAllowNetwork(true)
	if cfg := m.Get(); !cfg.AllowNetwork || !cfg.Enabled {
		t.Fatalf("SetAllowNetwork must only change AllowNetwork: %+v", cfg)
	}
	m.RefreshAllowNetwork(func() bool { return false })
	m.SetEnabled(false)
	if cfg := m.Get(); cfg.AllowNetwork || cfg.Enabled {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestDynamicBackendRebuildsClientWhenAllowNetworkChanges(t *testing.T) {
	m := NewConfigManager(Config{Enabled: true, BaseURL: "http://127.0.0.1:1", AuthToken: "t", SessionNamespace: "ns"})
	var built []bool
	d := NewDynamicBackend(m.Get, func(c Config) Backend {
		built = append(built, c.AllowNetwork)
		return &stubBackend{}
	})
	_ = d.Health(context.Background())
	m.SetAllowNetwork(true)
	_ = d.Health(context.Background())
	_ = d.Health(context.Background())
	if len(built) != 2 || built[0] || !built[1] {
		t.Fatalf("backend must be rebuilt exactly once per AllowNetwork change, got %v", built)
	}
}

type policyCall struct {
	baseURL string
	allow   bool
}

func TestSyncNetworkPolicyPushesChangesAndRevokesPreviousGateway(t *testing.T) {
	m := NewConfigManager(Config{BaseURL: "http://old", AuthToken: "t1", AllowNetwork: true})
	var calls []policyCall
	var failNext error
	m.SetNetworkPolicyApplier(func(_ context.Context, cfg Config, allow bool) error {
		if failNext != nil {
			return failNext
		}
		calls = append(calls, policyCall{cfg.BaseURL, allow})
		return nil
	})
	ctx := context.Background()

	if err := m.SyncNetworkPolicy(ctx); err != nil || len(calls) != 1 || calls[0] != (policyCall{"http://old", true}) {
		t.Fatalf("initial sync: calls=%v err=%v", calls, err)
	}
	if err := m.SyncNetworkPolicy(ctx); err != nil || len(calls) != 1 {
		t.Fatalf("unchanged state must not call the gateway again: %v", calls)
	}

	// Endpoint change and disable in one update: the old gateway must be revoked.
	m.ApplySnapshot(Config{BaseURL: "http://new", AuthToken: "t2", AllowNetwork: false})
	if err := m.SyncNetworkPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[policyCall]bool{}
	for _, c := range calls[1:] {
		got[c] = true
	}
	if len(calls) != 3 || !got[policyCall{"http://old", false}] || !got[policyCall{"http://new", false}] {
		t.Fatalf("old gateway not revoked: %v", calls)
	}

	// Failures are returned and retried, never recorded as applied.
	m.SetAllowNetwork(true)
	failNext = errors.New("gateway down")
	if err := m.SyncNetworkPolicy(ctx); err == nil {
		t.Fatal("failure must be returned")
	}
	failNext = nil
	n := len(calls)
	if err := m.SyncNetworkPolicy(ctx); err != nil || len(calls) != n+1 || calls[n] != (policyCall{"http://new", true}) {
		t.Fatalf("retry after failure: %v err=%v", calls[n:], err)
	}

	if err := NewConfigManager(Config{AllowNetwork: true}).SyncNetworkPolicy(ctx); err != nil {
		t.Fatalf("unconfigured manager must be a no-op: %v", err)
	}
}

func TestSyncNetworkPolicyKeepsOwnershipUntilDenyIsAcknowledged(t *testing.T) {
	ctx := context.Background()
	m := NewConfigManager(Config{BaseURL: "http://old", AuthToken: "t1", SessionNamespace: "ns", AllowNetwork: true})
	var calls []policyCall
	lostAck := true
	m.SetNetworkPolicyApplier(func(_ context.Context, cfg Config, allow bool) error {
		calls = append(calls, policyCall{cfg.BaseURL, allow})
		if allow && lostAck {
			return errors.New("response lost") // the gateway may have applied it anyway
		}
		return nil
	})
	if err := m.SyncNetworkPolicy(ctx); err == nil {
		t.Fatal("lost acknowledgement must be reported")
	}

	// The credentials are removed while the allow was never acknowledged: the old
	// gateway must still be told to deny.
	m.ApplySnapshot(Config{SessionNamespace: "ns"})
	calls = nil
	if err := m.SyncNetworkPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != (policyCall{"http://old", false}) {
		t.Fatalf("old gateway not revoked after credentials were removed: %v", calls)
	}
	calls = nil
	if err := m.SyncNetworkPolicy(ctx); err != nil || len(calls) != 0 {
		t.Fatalf("acknowledged deny must not be repeated: %v err=%v", calls, err)
	}
}

func TestSyncNetworkPolicyRevokesPreviousOwnerWhenNamespaceChanges(t *testing.T) {
	ctx := context.Background()
	m := NewConfigManager(Config{BaseURL: "http://gw", AuthToken: "t", SessionNamespace: "ns-a", AllowNetwork: true})
	var owners []string
	m.SetNetworkPolicyApplier(func(_ context.Context, cfg Config, allow bool) error {
		owners = append(owners, cfg.Owner()+map[bool]string{true: "+", false: "-"}[allow])
		return nil
	})
	if err := m.SyncNetworkPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	m.ApplySnapshot(Config{BaseURL: "http://gw", AuthToken: "t", SessionNamespace: "ns-b", AllowNetwork: true})
	owners = nil
	if err := m.SyncNetworkPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, o := range owners {
		got[o] = true
	}
	if len(owners) != 2 || !got["ns-a-"] || !got["ns-b+"] {
		t.Fatalf("namespace change must revoke the previous owner: %v", owners)
	}
}

// Two independent installations that kept the default namespace share one owner on
// a shared gateway, so neither may ever be told to allow networking.
func TestSyncNetworkPolicyNeverAllowsTheSharedDefaultOwner(t *testing.T) {
	ctx := context.Background()
	for range 2 {
		m := NewConfigManager(Config{BaseURL: "http://shared-gw", AuthToken: "t", SessionNamespace: DefaultSessionNamespace, AllowNetwork: true})
		var calls []policyCall
		m.SetNetworkPolicyApplier(func(_ context.Context, cfg Config, allow bool) error {
			calls = append(calls, policyCall{cfg.BaseURL, allow})
			return nil
		})
		if err := m.SyncNetworkPolicy(ctx); !errors.Is(err, ErrSharedOwner) {
			t.Fatalf("misconfiguration must be reported, got %v", err)
		}
		for _, c := range calls {
			if c.allow {
				t.Fatalf("allow was pushed for the shared owner: %v", calls)
			}
		}
	}
}
