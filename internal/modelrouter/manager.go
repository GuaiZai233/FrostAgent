package modelrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const configurationVersion = 1

type Snapshot struct {
	config          Configuration
	err             error
	credentials     map[string]snapshotCredential
	catalogRevision int64
}

// CatalogRevision identifies a published provider configuration, independently
// of an instance's route revision and without including credential values.
func (s *Snapshot) CatalogRevision() int64 { return s.catalogRevision }

type snapshotCredential struct {
	value string
	err   error
}

type Manager struct {
	*runtimescope.Scope
	mu                  sync.RWMutex
	path                string
	active              Configuration
	draft               Configuration
	secrets             *SecretBackend
	loadErr             error
	usage               atomic.Pointer[tokenusage.Store]
	ReserveEndpoints    func([]Endpoint) error
	db                  *storage.DB
	instanceID          string
	draftOwner          string
	draftPending        bool
	runtimeFallback     bool
	lastRuntimeSnapshot *Snapshot
}

// EnableRuntimeFallback allows an already configured instance to keep using
// its last coherent route/credential snapshot during a connection outage.
// Configuration management continues to report SQL errors.
func (m *Manager) EnableRuntimeFallback() {
	m.enableRuntimeFallback(context.Background())
}

func (m *Manager) enableRuntimeFallback(ctx context.Context) {
	m.mu.Lock()
	m.runtimeFallback = true
	m.mu.Unlock()
	_ = m.snapshot(ctx)
}

func NewSQL(db *storage.DB, instanceID string, scopes ...*runtimescope.Scope) *Manager {
	return newSQL(context.Background(), db, instanceID, runtimescope.First(scopes))
}

func newSQL(ctx context.Context, db *storage.DB, instanceID string, scope *runtimescope.Scope) *Manager {
	m := &Manager{Scope: scope, db: db, instanceID: instanceID, active: defaultConfiguration()}
	if err := lockSnapshot(ctx, db.ModelRouterMu.RLock, db.ModelRouterMu.TryRLock); err != nil {
		m.loadErr = err
		return m
	}
	defer db.ModelRouterMu.RUnlock()
	m.secrets, m.loadErr = newSQLSecretBackendContext(ctx, db, instanceID)
	if m.loadErr == nil {
		m.loadErr = m.loadSQLContext(ctx)
	}
	m.draft = cloneConfiguration(m.active)
	return m
}

func New(path string, scopes ...*runtimescope.Scope) *Manager {
	secrets, secretErr := newSecretBackend(path)
	m := &Manager{
		Scope:   runtimescope.First(scopes),
		path:    path,
		active:  defaultConfiguration(),
		secrets: secrets,
	}
	if secretErr != nil {
		m.loadErr = secretErr
	} else if err := m.load(); err != nil {
		m.loadErr = err
	}
	if secrets != nil {
		secrets.getenv = m.Getenv
	}
	m.draft = cloneConfiguration(m.active)
	return m
}

func defaultConfiguration() Configuration {
	bindings := make(map[Workload]Binding, len(Workloads))
	for _, workload := range Workloads {
		mode := BindingDisabled
		if workload == WorkloadReflection {
			mode = BindingFollowDialogue
		}
		bindings[workload] = Binding{Mode: mode}
	}
	return Configuration{
		Version:        configurationVersion,
		GlobalBindings: bindings,
		Endpoints:      []Endpoint{},
		Models:         []Model{},
		GroupOverrides: []GroupOverride{},
	}
}

func (m *Manager) load() error {
	data, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取模型路由配置失败: %w", err)
	}
	var cfg Configuration
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("解析模型路由配置失败: %w", err)
	}
	var legacy struct {
		Endpoints []struct {
			ID            string        `json:"id"`
			APIKey        string        `json:"api_key"`
			APIKeyStorage APIKeyStorage `json:"api_key_storage"`
			SecretFile    string        `json:"secret_file"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("解析旧版模型路由配置失败: %w", err)
	}
	legacyByID := make(map[string]struct {
		APIKey        string
		APIKeyStorage APIKeyStorage
		SecretFile    string
	}, len(legacy.Endpoints))
	for _, endpoint := range legacy.Endpoints {
		legacyByID[endpoint.ID] = struct {
			APIKey        string
			APIKeyStorage APIKeyStorage
			SecretFile    string
		}{endpoint.APIKey, endpoint.APIKeyStorage, endpoint.SecretFile}
	}
	for i := range cfg.Endpoints {
		legacyEndpoint := legacyByID[cfg.Endpoints[i].ID]
		if cfg.Endpoints[i].APIKeySource == "" && legacyEndpoint.APIKeyStorage != "" {
			cfg.Endpoints[i].APIKeySource = legacyEndpoint.APIKeyStorage
		}
		if cfg.Endpoints[i].APIKeyRef == "" && cfg.Endpoints[i].APIKeySource == APIKeyStorageSecretFile {
			cfg.Endpoints[i].APIKeyRef = legacyEndpoint.SecretFile
		}
	}
	normalizeConfiguration(&cfg)
	for i := range cfg.Endpoints {
		legacyEndpoint := legacyByID[cfg.Endpoints[i].ID]
		if err := m.secrets.StoreForMigration(cfg.Endpoints[i], legacyEndpoint.APIKey); err != nil {
			return fmt.Errorf("迁移 Endpoint %q 的 API Key 失败: %w", cfg.Endpoints[i].DisplayName, err)
		}
		switch cfg.Endpoints[i].APIKeySource {
		case APIKeyStorageManual:
			cfg.Endpoints[i].APIKeyConfigured = m.secrets.Configured(cfg.Endpoints[i])
		case APIKeyStorageWindowsCredentialManager:
			if legacyEndpoint.APIKey != "" {
				cfg.Endpoints[i].APIKeyConfigured = true
			}
		case APIKeyStorageEnv, APIKeyStorageSecretFile:
			cfg.Endpoints[i].APIKeyConfigured = cfg.Endpoints[i].APIKeyRef != ""
		}
	}
	if err := validateConfiguration(cfg); err != nil {
		return fmt.Errorf("模型路由配置无效: %w", err)
	}
	m.active = cfg
	if bytes.Contains(data, []byte(`"api_key"`)) || bytes.Contains(data, []byte(`"api_key_storage"`)) || bytes.Contains(data, []byte(`"secret_file"`)) {
		if err := writeAtomic(m.path, cfg); err != nil {
			return fmt.Errorf("清理旧版 API Key 配置失败: %w", err)
		}
	}
	return nil
}

func (m *Manager) LoadError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loadErr
}

func (m *Manager) IsSharedCatalog() bool {
	return m.db != nil && m.instanceID == ""
}

func (m *Manager) Active() Configuration {
	if m.db != nil {
		return m.sqlActive()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneConfiguration(m.active)
}

// ActiveChecked reports failures from this read instead of returning cached state.
func (m *Manager) ActiveChecked() (Configuration, error) {
	if m.db != nil {
		return m.sqlSnapshot()
	}
	return m.Active(), m.LoadError()
}

// State reads the active configuration and draft at one catalog revision.
func (m *Manager) State() (Configuration, Configuration, error) {
	return m.StateForOwner("")
}

func (m *Manager) StateForOwner(owner string) (Configuration, Configuration, error) {
	if m.db != nil {
		m.db.ModelRouterMu.RLock()
		defer m.db.ModelRouterMu.RUnlock()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.loadErr = m.loadSQL()
		if m.instanceID != "" {
			m.draft.Endpoints, m.draft.Models = m.active.Endpoints, m.active.Models
		}
		if m.instanceID == "" && m.draftOwner != "" && m.draftOwner != owner {
			return cloneConfiguration(m.active), cloneConfiguration(m.active), m.loadErr
		}
		return cloneConfiguration(m.active), cloneConfiguration(m.draft), m.loadErr
	}
	return m.Active(), m.Draft(), m.LoadError()
}

func (m *Manager) Draft() Configuration {
	if m.db != nil {
		return m.sqlDraft()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneConfiguration(m.draft)
}

func (m *Manager) Snapshot() *Snapshot { return m.snapshot(context.Background()) }

func (m *Manager) snapshot(ctx context.Context) *Snapshot {
	if m.db != nil {
		return m.sqlRuntimeSnapshot(ctx)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &Snapshot{config: cloneConfiguration(m.active), catalogRevision: m.active.Revision}
}

func (m *Manager) SaveDraft(cfg Configuration) error {
	return m.SaveDraftForOwner(cfg, "")
}

func (m *Manager) SaveDraftForOwner(cfg Configuration, owner string) error {
	if err := rejectGroupMediaOverrides(cfg); err != nil {
		return err
	}
	if m.db != nil {
		return m.saveSQLDraft(cfg, owner)
	}
	normalizeConfiguration(&cfg)
	if err := validateConfiguration(cfg); err != nil {
		return err
	}
	if m.db != nil {
		if err := validateSQLSources(cfg); err != nil {
			return err
		}
	}
	if m.ReserveEndpoints != nil {
		if err := m.ReserveEndpoints(cfg.Endpoints); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	previous := make(map[string]Endpoint, len(m.draft.Endpoints))
	for _, endpoint := range m.draft.Endpoints {
		previous[endpoint.ID] = endpoint
	}
	m.secrets.ReconcileDraft(cfg)
	for i := range cfg.Endpoints {
		endpoint := &cfg.Endpoints[i]
		old, sameReference := previous[endpoint.ID]
		sameReference = sameReference && old.APIKeySource == endpoint.APIKeySource && old.APIKeyRef == endpoint.APIKeyRef
		if sameReference {
			endpoint.APIKeyConfigured = old.APIKeyConfigured
		} else {
			switch endpoint.APIKeySource {
			case APIKeyStorageManual:
				endpoint.APIKeyConfigured = m.secrets.Configured(*endpoint)
			case APIKeyStorageEnv, APIKeyStorageSecretFile:
				endpoint.APIKeyConfigured = endpoint.APIKeyRef != ""
			case APIKeyStorageWindowsCredentialManager:
				endpoint.APIKeyConfigured = false
			}
		}
		if mutation, ok := m.secrets.DraftMutation(*endpoint); ok {
			endpoint.APIKeyConfigured = !mutation.Clear
		}
	}
	cfg.Revision = m.active.Revision
	m.draft = cloneConfiguration(cfg)
	return nil
}

func (m *Manager) SetDraftEndpointSecret(endpointID, apiKey string) (bool, error) {
	return m.SetDraftEndpointSecretForOwner(endpointID, apiKey, "")
}

func (m *Manager) SetDraftEndpointSecretForOwner(endpointID, apiKey, owner string) (bool, error) {
	if m.db != nil && m.instanceID != "" {
		return false, fmt.Errorf("请在全局模型供应商页面管理凭据")
	}
	if strings.TrimSpace(apiKey) == "" {
		return false, fmt.Errorf("API Key 为空；留空表示保留原 Secret")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkDraftOwner(owner); err != nil {
		return false, err
	}
	endpoint, err := endpointByID(m.draft, strings.TrimSpace(endpointID))
	if err != nil {
		return false, err
	}
	if !persistentSecretSource(endpoint.APIKeySource) {
		return false, fmt.Errorf("Endpoint %q 的 Secret 来源不接受手动写入", endpoint.DisplayName)
	}
	m.secrets.Stage(endpoint, apiKey, false)
	setEndpointConfigured(&m.draft, endpoint.ID, true)
	m.draftOwner = owner
	m.draftPending = true
	return true, nil
}

func (m *Manager) ClearDraftEndpointSecret(endpointID string) (bool, error) {
	return m.ClearDraftEndpointSecretForOwner(endpointID, "")
}

func (m *Manager) ClearDraftEndpointSecretForOwner(endpointID, owner string) (bool, error) {
	if m.db != nil && m.instanceID != "" {
		return false, fmt.Errorf("请在全局模型供应商页面管理凭据")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkDraftOwner(owner); err != nil {
		return false, err
	}
	endpoint, err := endpointByID(m.draft, strings.TrimSpace(endpointID))
	if err != nil {
		return false, err
	}
	if !persistentSecretSource(endpoint.APIKeySource) {
		return false, fmt.Errorf("Endpoint %q 的 Secret 来源不支持清除操作", endpoint.DisplayName)
	}
	m.secrets.Stage(endpoint, "", true)
	setEndpointConfigured(&m.draft, endpoint.ID, false)
	m.draftOwner = owner
	m.draftPending = true
	return false, nil
}

func (m *Manager) HasDraftSecretChanges() bool {
	return m.secrets.HasDraftChanges()
}

func (m *Manager) HasDraftSecretChangesForOwner(owner string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.draftOwner == owner && m.secrets.HasDraftChanges()
}

func (m *Manager) checkDraftOwner(owner string) error {
	if m.db != nil && m.instanceID == "" && m.draftOwner != "" && m.draftOwner != owner {
		return fmt.Errorf("共享供应商草稿正由其他编辑页面修改，请先完成该页面的编辑")
	}
	return nil
}

func (m *Manager) DiscardDraft() Configuration {
	cfg, _ := m.DiscardDraftForOwner("")
	return cfg
}

func (m *Manager) DiscardDraftForOwner(owner string) (Configuration, error) {
	if m.db != nil {
		return m.discardSQLDraft(owner)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.draft = cloneConfiguration(m.active)
	m.secrets.DiscardDraft()
	return cloneConfiguration(m.draft), nil
}

// ResetSharedDraft is an explicit recovery action for an abandoned editor.
// It only drops unpublished changes and never publishes staged credentials.
func (m *Manager) ResetSharedDraft() (Configuration, error) {
	if m.db == nil || m.instanceID != "" {
		return Configuration{}, fmt.Errorf("只能在全局模型供应商页面重置共享草稿")
	}
	return m.resetSQLCatalogDraft()
}

func (m *Manager) Publish() (Configuration, error) {
	return m.PublishForOwner("")
}

func (m *Manager) PublishForOwner(owner string) (Configuration, error) {
	return m.publishForOwner(owner, nil)
}

// PublishExpectedRoutes publishes only if the draft still matches the routes
// saved by this caller. The comparison and write share the publication lock.
func (m *Manager) PublishExpectedRoutes(expected Configuration) (Configuration, error) {
	if err := rejectGroupMediaOverrides(expected); err != nil {
		return Configuration{}, err
	}
	return m.publishForOwner("", &expected)
}

func (m *Manager) checkExpectedRouteDraft(expected Configuration) error {
	expected = cloneConfiguration(expected)
	draft := cloneConfiguration(m.draft)
	if expected.Revision != m.active.Revision || expected.Revision != draft.Revision ||
		expected.Version != draft.Version ||
		!reflect.DeepEqual(expected.GlobalBindings, draft.GlobalBindings) ||
		!reflect.DeepEqual(expected.GroupOverrides, draft.GroupOverrides) {
		return fmt.Errorf("模型路由草稿已被其他页面修改或配置已更新，请刷新后重试")
	}
	// SQL instances only own routes; shared catalog changes are independent.
	// File-backed managers own the catalog in the same configuration as well.
	if m.db == nil {
		for i := range expected.Endpoints {
			expected.Endpoints[i].APIKeyConfigured = false
		}
		for i := range draft.Endpoints {
			draft.Endpoints[i].APIKeyConfigured = false
		}
		if !reflect.DeepEqual(expected.Endpoints, draft.Endpoints) || !reflect.DeepEqual(expected.Models, draft.Models) {
			return fmt.Errorf("模型路由草稿已被其他页面修改，请刷新后重试")
		}
	}
	return nil
}

func (m *Manager) publishForOwner(owner string, expected *Configuration) (Configuration, error) {
	if m.db != nil {
		return m.publishSQL(owner, expected)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if expected != nil {
		if err := m.checkExpectedRouteDraft(*expected); err != nil {
			return Configuration{}, err
		}
	}
	cfg := cloneConfiguration(m.draft)
	normalizeConfiguration(&cfg)
	if err := validateConfiguration(cfg); err != nil {
		return Configuration{}, err
	}
	if m.db != nil {
		if err := validateSQLSources(cfg); err != nil {
			return Configuration{}, err
		}
	}
	cfg.Revision = m.active.Revision + 1
	rollbackSecrets, err := m.secrets.Apply(m.active, cfg)
	if err != nil {
		return Configuration{}, err
	}
	var persistErr error
	if m.db != nil {
		persistErr = m.writeSQL(cfg)
	} else {
		persistErr = writeAtomic(m.path, cfg)
	}
	if err := persistErr; err != nil {
		if rollbackErr := rollbackSecrets(); rollbackErr != nil {
			return Configuration{}, fmt.Errorf("写入模型路由配置失败: %v；恢复 Secret Backend 失败: %w", err, rollbackErr)
		}
		return Configuration{}, err
	}
	m.active = cloneConfiguration(cfg)
	m.draft = cloneConfiguration(cfg)
	m.secrets.DiscardDraft()
	m.loadErr = nil
	return cloneConfiguration(cfg), nil
}

func (m *Manager) Resolve(workload Workload, scope Scope) (Target, error) {
	return m.Snapshot().Resolve(workload, scope)
}

func (s *Snapshot) Resolve(workload Workload, scope Scope) (Target, error) {
	if s == nil {
		return Target{}, fmt.Errorf("model router snapshot is unavailable")
	}
	if s.err != nil {
		return Target{}, s.err
	}
	return resolveConfiguration(s.config, workload, scope)
}

func (s *Snapshot) LoadError() error {
	if s == nil {
		return fmt.Errorf("model router snapshot is unavailable")
	}
	return s.err
}

// IsUnavailable reports whether a route fails to resolve for any reason.
// Use Resolve to distinguish a disabled workload from a broken route.
func (s *Snapshot) IsUnavailable(workload Workload, scope Scope) bool {
	_, err := s.Resolve(workload, scope)
	return err != nil
}

func (m *Manager) Effective(scope Scope) []EffectiveBinding {
	snapshot := m.Snapshot()
	if snapshot.err != nil {
		return nil
	}
	result := make([]EffectiveBinding, 0, len(Workloads))
	for _, workload := range Workloads {
		binding, inherited := effectiveBinding(snapshot.config, workload, scope)
		item := EffectiveBinding{
			Workload:       workload,
			Binding:        binding,
			Inherited:      inherited,
			RuntimeApplied: RuntimeApplied(workload),
		}
		if target, err := resolveConfiguration(snapshot.config, workload, scope); err == nil {
			item.Target = &target
		}
		result = append(result, item)
	}
	return result
}

func resolveConfiguration(cfg Configuration, workload Workload, scope Scope) (Target, error) {
	binding, _ := effectiveBinding(cfg, workload, scope)
	if binding.Mode != BindingModel {
		return Target{}, ErrDisabled
	}
	if binding.ModelID == "" {
		return Target{}, fmt.Errorf("%s model binding has no model target", workload)
	}
	var model *Model
	for i := range cfg.Models {
		if cfg.Models[i].ID == binding.ModelID {
			model = &cfg.Models[i]
			break
		}
	}
	if model == nil || !model.Enabled {
		return Target{}, fmt.Errorf("model target %q is unavailable", binding.ModelID)
	}
	var endpoint *Endpoint
	for i := range cfg.Endpoints {
		if cfg.Endpoints[i].ID == model.EndpointID {
			endpoint = &cfg.Endpoints[i]
			break
		}
	}
	if endpoint == nil || !endpoint.Enabled {
		return Target{}, fmt.Errorf("endpoint %q is unavailable", model.EndpointID)
	}
	return Target{
		EndpointID:          endpoint.ID,
		EndpointDisplayName: endpoint.DisplayName,
		APIKeySource:        endpoint.APIKeySource,
		APIKeyRef:           endpoint.APIKeyRef,
		ModelID:             model.ID,
		ModelDisplayName:    model.DisplayName,
		BaseURL:             endpoint.BaseURL,
		APIFormat:           endpoint.APIFormat,
		UpstreamModel:       model.UpstreamModel,
		MaxInputTokens:      model.MaxInputTokens,
		Capabilities:        append([]string(nil), model.Capabilities...),
	}, nil
}

// BindingMode returns the effective selection before a follow-dialogue binding
// is resolved to its dialogue target.
func (s *Snapshot) BindingMode(workload Workload, scope Scope) (BindingMode, error) {
	if err := s.LoadError(); err != nil {
		return "", err
	}
	binding, _ := selectedBinding(s.config, workload, scope)
	return binding.Mode, nil
}

func effectiveBinding(cfg Configuration, workload Workload, scope Scope) (Binding, bool) {
	binding, inherited := selectedBinding(cfg, workload, scope)
	if workload != WorkloadDialogue && binding.Mode == BindingFollowDialogue {
		dialogue, _ := selectedBinding(cfg, WorkloadDialogue, scope)
		return dialogue, true
	}
	return binding, inherited
}

func selectedBinding(cfg Configuration, workload Workload, scope Scope) (Binding, bool) {
	scope = scope.Normalized()
	binding, inherited := globalBinding(cfg, workload, scope.GroupID != "")
	if scope.GroupID != "" {
		for _, override := range cfg.GroupOverrides {
			if platformsMatch(override.Platform, scope.Platform) && strings.TrimSpace(override.GroupID) == scope.GroupID {
				if binding, ok := override.Bindings[workload]; ok && binding.Mode != "" && binding.Mode != BindingInherit {
					return binding, false
				}
				break
			}
		}
	}
	return binding, inherited
}

func platformsMatch(a, b string) bool {
	aNorm := strings.ToLower(strings.TrimSpace(a))
	bNorm := strings.ToLower(strings.TrimSpace(b))
	if aNorm == bNorm {
		return true
	}
	if isQQPlatform(aNorm) && isQQPlatform(bNorm) {
		return true
	}
	return false
}

func isQQPlatform(p string) bool {
	return p == "" || p == "qq" || p == "onebot"
}

func canonicalPlatform(p string) string {
	norm := strings.ToLower(strings.TrimSpace(p))
	if isQQPlatform(norm) {
		return "qq"
	}
	return norm
}

func globalBinding(cfg Configuration, workload Workload, inherited bool) (Binding, bool) {
	binding, ok := cfg.GlobalBindings[workload]
	if !ok || binding.Mode == "" || binding.Mode == BindingInherit {
		return Binding{Mode: BindingDisabled}, true
	}
	return binding, inherited
}

func normalizeConfiguration(cfg *Configuration) {
	if cfg.Version == 0 {
		cfg.Version = configurationVersion
	}
	if cfg.GlobalBindings == nil {
		cfg.GlobalBindings = make(map[Workload]Binding)
	}
	for _, workload := range Workloads {
		binding, ok := cfg.GlobalBindings[workload]
		if workload == WorkloadReflection {
			if !ok || binding.Mode == "" || binding.Mode == BindingInherit {
				cfg.GlobalBindings[workload] = Binding{Mode: BindingFollowDialogue}
			}
			continue
		}
		if !ok || binding.Mode == "" || binding.Mode == BindingInherit {
			cfg.GlobalBindings[workload] = Binding{Mode: BindingDisabled}
		}
	}
	for i := range cfg.Endpoints {
		cfg.Endpoints[i].DisplayName = strings.TrimSpace(cfg.Endpoints[i].DisplayName)
		cfg.Endpoints[i].BaseURL = strings.TrimSpace(cfg.Endpoints[i].BaseURL)
		cfg.Endpoints[i].APIKeyRef = strings.TrimSpace(cfg.Endpoints[i].APIKeyRef)
		if cfg.Endpoints[i].APIKeySource == "" {
			cfg.Endpoints[i].APIKeySource = APIKeyStorageManual
		}
		switch cfg.Endpoints[i].APIKeySource {
		case APIKeyStorageManual, APIKeyStorageWindowsCredentialManager, APIKeyStorageEnv:
			if cfg.Endpoints[i].APIKeyRef == "" {
				cfg.Endpoints[i].APIKeyRef = defaultAPIKeyRef(cfg.Endpoints[i].APIKeySource, cfg.Endpoints[i].ID)
			}
		case APIKeyStorageSecretFile:
		}
		if cfg.Endpoints[i].APIKeySource == APIKeyStorageEnv || cfg.Endpoints[i].APIKeySource == APIKeyStorageSecretFile {
			cfg.Endpoints[i].APIKeyConfigured = cfg.Endpoints[i].APIKeyRef != ""
		}
	}
	for i := range cfg.Models {
		cfg.Models[i].DisplayName = strings.TrimSpace(cfg.Models[i].DisplayName)
		cfg.Models[i].UpstreamModel = strings.TrimSpace(cfg.Models[i].UpstreamModel)
		cfg.Models[i].EndpointID = strings.TrimSpace(cfg.Models[i].EndpointID)
		sort.Strings(cfg.Models[i].Capabilities)
	}
	for i := range cfg.GroupOverrides {
		cfg.GroupOverrides[i].Platform = strings.ToLower(strings.TrimSpace(cfg.GroupOverrides[i].Platform))
		cfg.GroupOverrides[i].GroupID = strings.TrimSpace(cfg.GroupOverrides[i].GroupID)
		if cfg.GroupOverrides[i].Bindings == nil {
			cfg.GroupOverrides[i].Bindings = make(map[Workload]Binding)
		}
		for workload, binding := range cfg.GroupOverrides[i].Bindings {
			if binding.Mode == "" || binding.Mode == BindingInherit {
				delete(cfg.GroupOverrides[i].Bindings, workload)
			}
		}
	}
}

func validateConfiguration(cfg Configuration) error {
	if cfg.Version != configurationVersion {
		return fmt.Errorf("unsupported configuration version %d", cfg.Version)
	}
	endpointNames := make(map[string]struct{})
	endpointIDs := make(map[string]Endpoint)
	for _, endpoint := range cfg.Endpoints {
		if endpoint.ID == "" || endpoint.DisplayName == "" || endpoint.BaseURL == "" {
			return fmt.Errorf("endpoint id, display name and base url are required")
		}
		nameKey := strings.ToLower(strings.TrimSpace(endpoint.DisplayName))
		if _, exists := endpointNames[nameKey]; exists {
			return fmt.Errorf("endpoint display name %q is duplicated", endpoint.DisplayName)
		}
		endpointNames[nameKey] = struct{}{}
		if _, exists := endpointIDs[endpoint.ID]; exists {
			return fmt.Errorf("endpoint id %q is duplicated", endpoint.ID)
		}
		if !api.Format(endpoint.APIFormat).Valid() {
			return fmt.Errorf("endpoint %q has unknown API format", endpoint.DisplayName)
		}
		parsed, err := url.Parse(endpoint.BaseURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("endpoint %q has an invalid http/https base url", endpoint.DisplayName)
		}
		if (parsed.RawQuery != "" && api.Format(endpoint.APIFormat) != api.Custom) || parsed.Fragment != "" {
			return fmt.Errorf("endpoint %q must not contain query or fragment", endpoint.DisplayName)
		}
		switch endpoint.APIKeySource {
		case APIKeyStorageManual, APIKeyStorageEnv, APIKeyStorageWindowsCredentialManager:
		case APIKeyStorageSecretFile:
			if endpoint.APIKeyRef == "" {
				return fmt.Errorf("endpoint %q secret file path is required", endpoint.DisplayName)
			}
		default:
			return fmt.Errorf("endpoint %q has unknown api key source", endpoint.DisplayName)
		}
		if endpoint.APIKeyRef == "" {
			return fmt.Errorf("endpoint %q api key reference is required", endpoint.DisplayName)
		}
		endpointIDs[endpoint.ID] = endpoint
	}
	modelNames := make(map[string]struct{})
	modelIDs := make(map[string]Model)
	for _, model := range cfg.Models {
		if model.ID == "" || model.DisplayName == "" || model.EndpointID == "" || model.UpstreamModel == "" {
			return fmt.Errorf("model id, display name, endpoint and upstream model are required")
		}
		nameKey := strings.ToLower(strings.TrimSpace(model.DisplayName))
		if _, exists := modelNames[nameKey]; exists {
			return fmt.Errorf("model display name %q is duplicated", model.DisplayName)
		}
		modelNames[nameKey] = struct{}{}
		if _, exists := modelIDs[model.ID]; exists {
			return fmt.Errorf("model id %q is duplicated", model.ID)
		}
		if _, exists := endpointIDs[model.EndpointID]; !exists {
			return fmt.Errorf("model %q references a missing endpoint", model.DisplayName)
		}
		if model.MaxInputTokens < 0 {
			return fmt.Errorf("model maximum input tokens must be nonnegative")
		}
		modelIDs[model.ID] = model
	}
	for workload := range cfg.GlobalBindings {
		if !knownWorkload(workload) {
			return fmt.Errorf("global bindings contain unknown workload %q", workload)
		}
	}
	for _, workload := range Workloads {
		binding := cfg.GlobalBindings[workload]
		if workload == WorkloadReflection && binding.Mode == BindingDisabled {
			return fmt.Errorf("global reflection binding cannot be disabled")
		}
		if err := validateBinding(binding, modelIDs, endpointIDs, false, workload != WorkloadDialogue && workload != WorkloadEmbedding); err != nil {
			return fmt.Errorf("global %s binding: %w", workload, err)
		}
	}
	groupKeys := make(map[string]string)
	for _, group := range cfg.GroupOverrides {
		if strings.TrimSpace(group.Platform) == "" || strings.TrimSpace(group.GroupID) == "" {
			return fmt.Errorf("group override platform and group id are required")
		}
		canonPlatform := canonicalPlatform(group.Platform)
		canonGroupID := strings.TrimSpace(group.GroupID)
		key := canonPlatform + "\x00" + canonGroupID
		if firstPlatform, exists := groupKeys[key]; exists {
			if strings.EqualFold(strings.TrimSpace(firstPlatform), strings.TrimSpace(group.Platform)) {
				return fmt.Errorf("group override %s/%s is duplicated", group.Platform, group.GroupID)
			}
			return fmt.Errorf("group override %s/%s conflicts with canonical QQ platform override %s/%s", group.Platform, group.GroupID, firstPlatform, group.GroupID)
		}
		groupKeys[key] = group.Platform
		for workload, binding := range group.Bindings {
			if !knownWorkload(workload) {
				return fmt.Errorf("group %s/%s has unknown workload %q", group.Platform, group.GroupID, workload)
			}
			if (workload == WorkloadReflection || workload == WorkloadEmbedding) && binding.Mode == BindingDisabled {
				return fmt.Errorf("group %s/%s %s binding cannot be disabled", group.Platform, group.GroupID, workload)
			}
			if err := validateBinding(binding, modelIDs, endpointIDs, true, workload != WorkloadDialogue && workload != WorkloadEmbedding); err != nil {
				return fmt.Errorf("group %s/%s %s binding: %w", group.Platform, group.GroupID, workload, err)
			}
		}
	}
	return nil
}

func validateSQLSources(cfg Configuration) error {
	for _, endpoint := range cfg.Endpoints {
		if endpoint.APIKeySource == APIKeyStorageEnv {
			return fmt.Errorf("endpoint %q cannot use process environment in SQL storage", endpoint.DisplayName)
		}
	}
	return nil
}

func validateBinding(binding Binding, models map[string]Model, endpoints map[string]Endpoint, allowInherit, allowFollowDialogue bool) error {
	switch binding.Mode {
	case BindingDisabled:
		if binding.ModelID != "" {
			if _, ok := models[binding.ModelID]; !ok {
				return fmt.Errorf("remembered model %q does not exist", binding.ModelID)
			}
		}
		return nil
	case BindingInherit:
		if allowInherit {
			return nil
		}
		return fmt.Errorf("inherit is not valid globally")
	case BindingFollowDialogue:
		if allowFollowDialogue {
			return nil
		}
		return fmt.Errorf("dialogue cannot follow itself")
	case BindingModel:
		model, ok := models[binding.ModelID]
		if !ok {
			return fmt.Errorf("model %q does not exist", binding.ModelID)
		}
		endpoint, ok := endpoints[model.EndpointID]
		if !ok {
			return fmt.Errorf("endpoint %q does not exist", model.EndpointID)
		}
		if !model.Enabled || !endpoint.Enabled {
			return fmt.Errorf("referenced model and endpoint must be enabled")
		}
		return nil
	default:
		return fmt.Errorf("unknown binding mode %q", binding.Mode)
	}
}

// rejectGroupMediaOverrides refuses explicit group-level media bindings at the
// API boundary. They are never persisted (older binaries reject the unknown
// workload in every override), so accepting one would report success for a
// setting that silently never takes effect. It must run before any JSON clone,
// which strips these bindings.
func rejectGroupMediaOverrides(cfg Configuration) error {
	for _, group := range cfg.GroupOverrides {
		if binding, ok := group.Bindings[WorkloadMedia]; ok && binding.Mode != "" && binding.Mode != BindingInherit {
			return fmt.Errorf("group %s/%s: the media workload can only be configured globally", group.Platform, group.GroupID)
		}
	}
	return nil
}

func knownWorkload(workload Workload) bool {
	for _, candidate := range Workloads {
		if candidate == workload {
			return true
		}
	}
	return false
}

func cloneConfiguration(cfg Configuration) Configuration {
	data, _ := json.Marshal(cfg)
	var cloned Configuration
	_ = json.Unmarshal(data, &cloned)
	normalizeConfiguration(&cloned)
	return cloned
}

func setEndpointConfigured(cfg *Configuration, endpointID string, configured bool) {
	for i := range cfg.Endpoints {
		if cfg.Endpoints[i].ID == endpointID {
			cfg.Endpoints[i].APIKeyConfigured = configured
			return
		}
	}
}

func writeAtomic(path string, cfg Configuration) error {
	return writeJSONAtomic(path, cloneConfiguration(cfg), "模型路由配置")
}

func writeJSONAtomic(path string, value any, label string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建%s目录失败: %w", label, err)
	}
	tmp, err := os.CreateTemp(dir, ".model-router-*.tmp")
	if err != nil {
		return fmt.Errorf("创建%s临时文件失败: %w", label, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("设置%s权限失败: %w", label, err)
	}
	encoder := json.NewEncoder(tmp)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		tmp.Close()
		return fmt.Errorf("序列化%s失败: %w", label, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("同步%s失败: %w", label, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭%s临时文件失败: %w", label, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("原子替换%s失败: %w", label, err)
	}
	return nil
}
