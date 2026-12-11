package settings

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

func sandboxConfigError(err error) error {
	if errors.Is(err, sandbox.ErrSharedOwner) {
		return fmt.Errorf("开启「允许沙箱联网」前，请将「沙箱会话命名空间」设为本部署独有的名称（例如 my-frostagent），默认名称 %s 不可用于联网", sandbox.DefaultSessionNamespace)
	}
	// Config.Validate prefixes its remaining errors with the affected setting.
	// Use only the key so the response never echoes values such as a gateway URL.
	key, _, _ := strings.Cut(err.Error(), " ")
	switch key {
	case "SANDBOX_BASE_URL":
		return errors.New("请在「沙箱网关地址」填写有效的 HTTP 或 HTTPS 地址，例如 https://sandbox.example.com")
	case "SANDBOX_AUTH_TOKEN":
		return errors.New("开启「启用隔离命令执行」前，请填写「沙箱网关 Token」")
	case "SANDBOX_SESSION_NAMESPACE":
		return errors.New("请在「沙箱会话命名空间」填写本部署独有的名称，例如 my-frostagent")
	default:
		return errors.New("沙箱配置校验未通过，请检查「沙箱」中的设置")
	}
}

// Validate the final adapter configuration before any setting is committed.
// In particular, a draft may set the mode and its required URL together, but
// clearing the active client's URL alone must not stop a working runtime.
func (s *Service) validateConnectionChanges(changes map[string]*string) error {
	for _, adapter := range []string{"ONEBOT"} {
		affected := false
		for _, suffix := range []string{"_WS_ENABLED", "_WS_MODE", "_WS_URL", "_WS_TOKEN", "_WS_INBOUND_TOKEN"} {
			if _, ok := changes[adapter+suffix]; ok {
				affected = true
			}
		}
		if !affected {
			continue
		}
		get := func(key string) string {
			if value, changed := changes[key]; changed {
				if value == nil {
					return ""
				}
				return *value
			}
			if s.config != nil {
				return s.config.Get(key)
			}
			return os.Getenv(key)
		}
		if _, err := wsclient.Load(get, adapter); err != nil {
			return fmt.Errorf("%s 连接配置无效: %w", adapter, err)
		}
	}
	return s.validateSandboxNetworkChange(changes)
}

// validateSandboxNetworkChange rejects enabling sandbox networking while the
// effective session namespace is the default shared by all installations.
func (s *Service) validateSandboxNetworkChange(changes map[string]*string) error {
	get := func(key string) string {
		if value, changed := changes[key]; changed {
			if value == nil {
				return ""
			}
			return *value
		}
		if store := s.store(key); store != nil {
			return store.Get(key)
		}
		return os.Getenv(key)
	}
	_, a := changes["SANDBOX_ALLOW_NETWORK"]
	_, n := changes["SANDBOX_SESSION_NAMESPACE"]
	if !a && !n {
		return nil
	}
	cfg := sandbox.LoadConfig(get)
	if cfg.AllowNetwork && cfg.SharedOwner() {
		return sandboxConfigError(sandbox.ErrSharedOwner)
	}
	return nil
}

func (s *Service) validateSandboxCandidate(changes map[string]*string) error {
	affectedSandbox := false
	for key := range changes {
		affectedSandbox = affectedSandbox || strings.HasPrefix(key, "SANDBOX_")
	}
	if affectedSandbox {
		get := func(key string) string {
			if value, ok := changes[key]; ok {
				if value == nil {
					return ""
				}
				return *value
			}
			// Match SQL runtime apply, including its handling of legacy aliases.
			if s.global != nil && s.global.IsDatabase() {
				return s.global.Get(key)
			}
			if store := s.store(key); store != nil {
				return store.Get(key)
			}
			return os.Getenv(key)
		}
		cfg := sandbox.LoadConfig(get)
		if err := cfg.Validate(); err != nil {
			return sandboxConfigError(err)
		}
		if !cfg.Enabled {
			// Execution can be disabled while the manager still reconciles policy.
			if cfg.AllowNetwork && cfg.SharedOwner() {
				return sandboxConfigError(sandbox.ErrSharedOwner)
			}
			if cfg.AuthToken != "" {
				if err := cfg.ValidateGatewayURL(); err != nil {
					return sandboxConfigError(err)
				}
			}
		}
	}

	return nil
}

// validateListenerChanges checks the listener pair that applying changes would
// produce, so a dry run rejects addresses the listener apply step rejects.
func (s *Service) validateListenerChanges(changes map[string]*string) error {
	_, listenChanged := changes["LISTEN_ADDR"]
	_, wsChanged := changes["WS_LISTEN_ADDR"]
	if !listenChanged && !wsChanged {
		return nil
	}
	final := func(key, fallback string) string {
		value := ""
		if changed, ok := changes[key]; ok {
			if changed != nil {
				value = *changed
			}
		} else if store := s.store(key); store != nil {
			value = store.Get(key)
		}
		if value == "" {
			return fallback
		}
		return value
	}
	return instanceconfig.ValidateListeners(final("LISTEN_ADDR", instanceconfig.DefaultListenAddr),
		final("WS_LISTEN_ADDR", instanceconfig.DefaultWSListenAddr))
}
