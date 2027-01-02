package instance

import (
	"errors"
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
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

type Runtime struct {
	Scope          *runtimescope.Scope
	Engine         *llm.Engine
	Handler        http.Handler
	Onebot         *onebot.Adapter
	stickers       *runtimeStickers // P7 compatibility until the sticker migration
	models         *runtimeModels
	nativeTools    *runtimeNativeTools
	classifier     *security.LLMClassifier
	security       *security.Controller
	startLegacy    func()
	startPlatform  func()
	backgroundOnce sync.Once
	publishOnce    sync.Once
	assembly       *runtimeAssembly
	plugins        pluginSet
	stopping       *atomic.Bool
	// Management handlers may opt into releasing the transient instance
	// operation lock while waiting on upstream requests; their provider run
	// gate owns cancellation and late-result rejection.
	releaseOperationLock func(method, path string) bool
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
	additionalPlugins                     pluginDefinitions
}

// The default distribution still supplies a compatibility constructor for
// unported business features. Host resources and management stand on their own.
func buildRuntime(host runtimeHost, configure func(*runtimeBuild) error) (_ *Runtime, err error) {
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
	scope := runtimescope.New(config, host.global, logger)
	logger.SetSessionImageBackend(sqlSessionImages{db: host.db, instanceID: host.instanceID, quota: SessionImageQuotaBytes})
	scope.SetInstanceID(host.instanceID)
	if !enabled {
		scope.Cancel()
	}
	r := &Runtime{
		Scope: scope, assembly: newAssembly(scope), plugins: newPluginSet(host), stopping: new(atomic.Bool),
		security: host.securityController,
	}
	complete := false
	defer func() {
		if !complete {
			if closeErr := r.assembly.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	b := &runtimeBuild{runtimeHost: host, Runtime: r}
	if err := b.prepare(configure); err != nil {
		return nil, err
	}
	r.plugins.initialize(r, b.managedPlugins)
	complete = true
	return r, nil
}

// PluginQuota returns the trusted host quota configuration/usage seam for this
// runtime generation. It is never exposed as a guest service operation.
func (r *Runtime) PluginQuota() *pluginquota.Manager {
	if r == nil || r.assembly == nil {
		return nil
	}
	return r.assembly.quotas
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
		if r.classifier != nil {
			r.security.SetInstanceClassifier(r.Scope.InstanceID(), r.classifier)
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
		if r.nativeTools != nil {
			r.Scope.Go(func() { r.nativeTools.chat.Run(r.Scope.Context()) })
		}
		if r.startLegacy != nil {
			r.startLegacy()
		}
		if r.startPlatform != nil {
			r.startPlatform()
		}
	})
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
	if r.security != nil && r.classifier != nil {
		r.security.Watchdog.ReleaseInstanceClassifier(r.Scope.InstanceID(), r.classifier)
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
