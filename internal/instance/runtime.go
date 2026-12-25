package instance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

type Runtime struct {
	Scope          *runtimescope.Scope
	Engine         *llm.Engine
	Handler        http.Handler
	Onebot         *onebot.Adapter
	scheduledTasks *scheduledtasks.Service
	backgroundOnce sync.Once
	onebotClient   bool
	publishOnce    sync.Once
	assembly       *runtimeAssembly
	plugins        pluginSet
	stopping       *atomic.Bool
}

// Manager-owned dependencies are borrowed for a single build. Neither a
// candidate rollback nor a generation stop owns DB, MCP or shared policy.
type runtimeHost struct {
	dir, prefix, wsListenAddr, instanceID string
	enabled                               bool
	config, global                        *instanceconfig.Store
	logger                                *logs.Store
	billingClient                         *billing.Client
	mcpManager                            *mcp.Manager
	mcpGetenv                             func(string) string
	sandboxManager                        *sandbox.ConfigManager
	securityController                    *security.Controller
	db                                    *storage.DB
	settingsWriteMu                       tools.ConfigWriteLock
}

func buildRuntime(dir, prefix, wsListenAddr string, config, global *instanceconfig.Store, logger *logs.Store, billingClient *billing.Client, mcpManager *mcp.Manager, mcpGetenv func(string) string, sandboxManager *sandbox.ConfigManager, instanceID string, enabled bool, securityController *security.Controller, db *storage.DB, settingsWriteMu tools.ConfigWriteLock) (*Runtime, error) {
	return buildRuntimeWithModules(runtimeHost{
		dir: dir, prefix: prefix, wsListenAddr: wsListenAddr, instanceID: instanceID, enabled: enabled,
		config: config, global: global, logger: logger, billingClient: billingClient,
		mcpManager: mcpManager, mcpGetenv: mcpGetenv, sandboxManager: sandboxManager,
		securityController: securityController, db: db, settingsWriteMu: settingsWriteMu,
	}, builtinRuntimeModules())
}

func builtinRuntimeModules() []RuntimeModule {
	return []RuntimeModule{
		{"models", nil, initModels},
		{"memory", []string{"models"}, initMemory},
		{"tools", nil, initTools},
		{"actionscat", nil, initActionsCat},
		{"stickers", []string{"models"}, initStickers},
		{"skills", []string{"memory", "tools"}, initSkills},
		{"awareness", nil, initAwareness},
		{"agent", []string{"models", "memory", "tools", "skills"}, initAgent},
		{"balance-query", []string{"agent"}, initBalanceQuery},
		{"plugin-storage", []string{"agent"}, initPluginStorage},
		{"history-tools", []string{"agent"}, initHistoryTools},
		{"agent-tools", []string{"agent"}, initAgentTools},
		{"management", []string{"agent", "stickers", "actionscat"}, initManagement},
		{"platform", []string{"agent", "stickers", "actionscat"}, initPlatform},
		{"runtime-info", []string{"platform"}, initRuntimeInfo},
		// Stop the independent usage collector before closing connections,
		// then stop compactor timers before waiting for the canceled scope.
		{"storage-usage", []string{"platform"}, initStorageUsage},
	}
}

func initAwareness(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	c.services.awareness = proactive.NewAwarenessModule(d.scope.Getenv)
	return c, nil
}

func buildRuntimeWithModules(host runtimeHost, modules []RuntimeModule) (*Runtime, error) {
	if host.config == nil || host.logger == nil || host.db == nil {
		return nil, fmt.Errorf("runtime requires configuration, logger and database")
	}
	dir, config, logger, enabled := host.dir, host.config, host.logger, host.enabled
	if err := safeTree(dir); err != nil {
		return nil, err
	}
	if err := logger.EnablePersistence(filepath.Join(dir, "logs"), logs.PersistentBudget(config.Get(logs.LogBudgetKey))); err != nil {
		logger.Warn(logs.SYSTEM, "部分历史日志无法恢复，请检查实例持久化状态")
	}
	if config.AccessError() != nil {
		return nil, config.AccessError()
	}
	if enabled && config.Error() != nil {
		return nil, config.Error()
	}
	onebotConnection, onebotError := wsclient.Load(config.Get, "ONEBOT")
	if enabled && onebotError != nil {
		return nil, fmt.Errorf("OneBot connection: %w", onebotError)
	}
	scope := runtimescope.New(config, host.global, logger)
	logger.SetSessionImageBackend(sqlSessionImages{db: host.db, instanceID: host.instanceID, quota: SessionImageQuotaBytes})
	scope.SetInstanceID(host.instanceID)
	if !enabled {
		scope.Cancel()
	}
	stopping := new(atomic.Bool)
	a := new(runtimeAssembly)
	deps := RuntimeDependencies{runtimeHost: host, scope: scope, connection: onebotConnection, stopping: stopping}
	if err := a.init(deps, modules); err != nil {
		return nil, err
	}
	s := a.services
	if s.models == nil || s.memory == nil || s.features == nil || s.actions == nil || s.stickers == nil || s.skills == nil || s.awareness == nil || s.dispatcher == nil || s.platform == nil || s.usage == nil {
		_ = a.Close()
		return nil, fmt.Errorf("incomplete runtime services")
	}
	// Final host wiring: modules only contribute services. Nothing is visible
	// to a caller until all constructors, routes and tool schemas succeeded.
	s.engine.StorageUsage = s.usage
	s.engine.Awareness = &llm.AwarenessService{Engine: s.engine, Module: s.awareness, Resolve: s.platform.resolveAwareness}
	s.dispatcher.RegisterAdapter(s.platform.adapter)
	rt := &Runtime{
		Scope: scope, Engine: s.engine, Handler: a.mux, Onebot: s.platform.adapter,
		scheduledTasks: s.platform.scheduled, assembly: a,
		plugins:      newPluginSet(host),
		stopping:     stopping,
		onebotClient: !onebotConnection.Disabled && onebotConnection.Mode == wsclient.Forward,
	}
	rt.plugins.initialize(rt)
	return rt, nil
}

// PluginQuota returns the trusted host quota configuration/usage seam for this
// runtime generation. It is never exposed as a guest service operation.
func (r *Runtime) PluginQuota() *pluginquota.Manager {
	if r == nil || r.assembly == nil {
		return nil
	}
	return r.assembly.services.quotas
}

// publish installs the instance classifier under the Manager's publication
// lock, before the adapter can admit a reverse connection. It starts no work.
func (r *Runtime) publish() {
	r.publishOnce.Do(func() {
		done, ok := r.Scope.Enter()
		if !ok {
			return
		}
		defer done()
		if classifier := r.assembly.services.models.classifier; classifier != nil {
			r.Engine.Security.SetInstanceClassifier(r.Engine.InstanceID, classifier)
		}
	})
}

// StartBackground starts activation-owned workers only after the runtime is
// published. Building disabled or rollback candidates never initiates a dial.
func (r *Runtime) StartBackground() {
	if r == nil || r.Scope == nil || r.Scope.Context().Err() != nil {
		return
	}
	r.backgroundOnce.Do(func() {
		done, ok := r.Scope.Enter()
		if !ok {
			return
		}
		defer done()
		r.publish()
		r.assembly.eventHub.Start()
		r.assembly.lifecycle.Start()
		r.plugins.start(r)
		r.assembly.events.Start()
		summarizer := r.assembly.services.stickers.summarizer
		r.Scope.Go(r.Engine.SessionManager.RunCleanup)
		summarizer.Start()
		summarizer.EnqueueUnsummarized()
		if r.Engine.SessionManager.Checkpoints != nil {
			r.Scope.Go(func() { r.Engine.SessionManager.Checkpoints.Run(r.Scope.Context()) })
		}
		if r.Engine.ChatHistory != nil {
			r.Scope.Go(func() { r.Engine.ChatHistory.Run(r.Scope.Context()) })
		}
		r.StartEmbeddings()
		if r.Engine.Awareness != nil {
			r.Scope.Go(func() { r.Engine.Awareness.Run(r.Scope.Context()) })
		}
		if r.scheduledTasks != nil {
			r.Scope.Go(func() { r.scheduledTasks.Run(r.Scope.Context()) })
		}
		if r.onebotClient {
			r.Scope.Go(func() { r.Onebot.RunClient(r.Scope.Context()) })
		}
	})
}
func (r *Runtime) StartEmbeddings() {
	if r != nil && r.Engine != nil && r.Engine.MemoryEmbeddings != nil && r.Scope.Context().Err() == nil {
		r.Engine.MemoryEmbeddings.Start()
	}
}

func (r *Runtime) beginStop() {
	if r != nil && r.stopping != nil {
		r.stopping.Store(true)
	}
}

func (r *Runtime) isStopping() bool {
	return r != nil && r.stopping != nil && r.stopping.Load()
}

func (r *Runtime) Stop() {
	r.beginStop()
	r.plugins.stop()
	_ = r.assembly.Close()
	// Keep security available through drain. A failed or unpublished candidate
	// cannot remove a provider installed by another generation.
	if security := r.Engine.Security; security != nil {
		security.Watchdog.ReleaseInstanceClassifier(r.Engine.InstanceID, r.assembly.services.models.classifier)
	}
}

func resolveSecurityGatewayTimeout(scope *runtimescope.Scope, fallback time.Duration) time.Duration {
	if fallback <= 0 {
		fallback = security.DefaultClassifierTimeout
	}
	keys := []string{"SECURITY_GATEWAY_TIMEOUT", "SECURITY_CLASSIFIER_TIMEOUT"}
	for _, key := range keys {
		raw := ""
		if scope != nil {
			raw = strings.TrimSpace(scope.Getenv(key))
		} else {
			raw = strings.TrimSpace(os.Getenv(key))
		}
		if raw != "" {
			val, err := time.ParseDuration(raw)
			if err != nil || val <= 0 {
				if scope != nil {
					scope.Log().Warn(
						logs.SYSTEM,
						fmt.Sprintf("%s=%q 不是有效的正数时长，使用默认值 %s", key, raw, fallback),
					)
				}
				return fallback
			}
			return val
		}
	}
	return fallback
}

func durationFromEnv(scope *runtimescope.Scope, name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(scope.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		scope.Log().Warn(
			logs.SYSTEM,
			fmt.Sprintf("%s=%q 不是有效的正数时长，使用默认值 %s", name, raw, fallback),
		)
		return fallback
	}
	return value
}

// sandboxBackend keeps a missing sandbox as a nil interface. Storing a nil
// *DynamicBackend directly would make the engine's nil check pass and panic
// on the first Exec.
func sandboxBackend(backend *sandbox.DynamicBackend) sandbox.Backend {
	if backend == nil {
		return nil
	}
	return backend
}

func positiveIntFromEnv(scope *runtimescope.Scope, name string, fallback int) int {
	raw := strings.TrimSpace(scope.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		scope.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s=%q 不是有效的正整数，使用默认值 %d", name, raw, fallback))
		return fallback
	}
	return value
}
