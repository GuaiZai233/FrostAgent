package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/replyformat"
	"github.com/GuaiZai233/FrostAgent/internal/richimage"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/joho/godotenv"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
)

// envEntry defines metadata for a known environment variable.
type envEntry struct {
	Description     string
	IsSecret        bool
	RequiresRestart bool // A changed value rebuilds instance runtimes through the SQL Settings RPC.
	AllowMultiline  bool
}

// WriteStateHeader carries uncertainty through the instance HTTP gateway even
// when Connect has already compressed or framed the response body.
const WriteStateHeader = "X-FrostAgent-Write-State"

type managedGlobalApplyKey struct{}

// WithManagedGlobalApply marks a batch whose changes will be applied by its
// manager after the handler returns. before is the manager's pre-write snapshot.
func WithManagedGlobalApply(ctx context.Context, before map[string]string) context.Context {
	return context.WithValue(ctx, managedGlobalApplyKey{}, before)
}

// knownEnvVars is the registry of all env keys the settings page manages.
var knownEnvVars = map[string]envEntry{
	chathistory.PrivateEnabledKey:              {"是否保存私聊原文（默认开启；关闭后保留已有档案）", false, false, false},
	chathistory.GroupWhitelistKey:              {"群聊原文持久化白名单（默认空；群内未触发回复的消息也记录；移除后保留历史）", false, false, false},
	qqextend.TargetGroupsKey:                   {"普通用户通过 QQ 扩展消息跨会话发送的目标群白名单，留空则禁止；机器人管理员不受此限制", false, false, false},
	qqextend.TargetUsersKey:                    {"普通用户通过 QQ 扩展消息跨会话私发的目标 QQ 号白名单，留空则禁止；机器人管理员不受此限制", false, false, false},
	proactive.AwarenessEnabled:                 {"主动感知：不定期自动注入提示词，主动开启私聊或群聊话题", false, true, false},
	proactive.AwarenessInterval:                {"主动感知活跃阈值，例如 30m - 2h", false, true, false},
	proactive.AwarenessQuietHoursEnabled:       {"主动感知免打扰开关，默认开启", false, true, false},
	proactive.AwarenessQuietHoursStart:         {"主动感知免打扰开始时间（服务端本地时区），默认 23:00", false, true, false},
	proactive.AwarenessQuietHoursEnd:           {"主动感知免打扰结束时间（服务端本地时区），默认 07:00", false, true, false},
	proactive.AwarenessPrivateWhitelistEnabled: {"主动感知是否仅对私聊白名单生效", false, true, false},
	proactive.AwarenessPrivateWhitelist:        {"主动感知私聊用户白名单", false, true, false},
	proactive.AwarenessGroupWhitelistEnabled:   {"主动感知是否仅对群聊白名单生效", false, true, false},
	proactive.AwarenessGroupWhitelist:          {"主动感知群聊白名单", false, true, false},

	"ENABLE_THINKING_STATUS":               {"当Bot开始思考轮次时，展示正在输入的标识（默认开启）。（QQ：对方正在输入……; Telegram：Typing…）", false, false, false},
	"ENABLE_MULTI_SEGMENT_REPLY":           {"是否允许多段回复", false, true, false},
	"BALANCE_QUERY_CONFIG":                 {"额度查询请求与凭据配置。专用接口保存或清除配置时，值发生变化会重建实例运行时。", true, true, false},
	"DISABLED_TOOLS":                       {"已关闭的原生工具名称（JSON 数组）。专用开关更改此值时会重建实例运行时。", false, true, false},
	richimage.ThemeModeKey:                 {"渲染图片深浅色模式：model（默认，由模型传参决定）；day_night（服务端 20:00 至次日 04:00 深色，其余浅色，忽略模型参数）", false, true, false},
	timesleep.TimeoutKey:                   {"time_sleep 单次挂起超时秒数，默认 60，达到上限时报 Timeout", false, true, false},
	"MULTI_SEGMENT_REPLY_MAX_SEGMENTS":     {"多段回复分段上限（0 或留空为不限制；1 视为关闭多段回复；超出时随机保留上限数量的分段，其余丢弃）", false, true, false},
	"LISTEN_ADDR":                          {"HTTP 监听地址，保存时管理面会重新绑定", false, false, false},
	"WS_LISTEN_ADDR":                       {"WebSocket 监听地址，保存时会重新绑定并重载实例运行时", false, true, false},
	"ONEBOT_WS_ENABLED":                    {"启用 OneBot 真实 Endpoint 连接（默认 true，不影响网页直接对话）", false, true, false},
	"ONEBOT_WS_MODE":                       {"OneBot：reverse 反向（FA 作为服务端）；forward 正向（FA 作为客户端）", false, true, false},
	"ONEBOT_WS_URL":                        {"OneBot 正向 WebSocket Endpoint 地址", false, true, false},
	"ONEBOT_WS_TOKEN":                      {"OneBot 正向 WebSocket 访问令牌", true, true, false},
	"ONEBOT_WS_INBOUND_TOKEN":              {"OneBot 反向 WebSocket 入站令牌", true, true, false},
	"HTTP_ALLOWED_ORIGINS":                 {"管理面允许的跨域 Origin，多个值以英文逗号分隔，后续 HTTP 请求使用新规则", false, false, false},
	"WS_ALLOWED_ORIGINS":                   {"允许的 WebSocket Origin，后续 WebSocket 握手使用新规则", false, false, false},
	"SECURITY_CONTROL_MODE":                {"全局安全控制模式", false, false, false},
	"SYSTEM_PROMPT":                        {"系统提示词", false, false, true},
	"LOG_STORAGE_MIB":                      {"持久化日志预算（MiB，包含图片，超限删除最旧记录）", false, false, false},
	"MAX_CONTEXT_MESSAGES":                 {"最多保留的消息数", false, false, false},
	"ENABLE_AT_IN_GROUP_MSG":               {"是否开启群聊回复前艾特", false, false, false},
	"GROUP_REPLY_ON_MENTION":               {"群聊被@或名称/别名提及时触发对话回复（false 则群聊消息不回复）", false, false, false},
	"ENABLE_POKE":                          {"允许发送戳一戳行为", false, false, false},
	"POKE_CUSTOM_TEXT":                     {"一旦Bot被戳，发送给LLM的附加消息。", false, false, false},
	"POKE_COOLDOWN_SECONDS":                {"戳一戳冷却时间（秒），每个群/私聊独立，同群所有人共享；默认 30 秒", false, false, false},
	"BOT_NAME":                             {"机器人主名称，用于群聊文本唤醒", false, false, false},
	"BOT_ALIASES":                          {"机器人文本唤醒别名，多个名称以英文逗号分隔；名称或别名忽略英文字母大小写和空格，纯英文按整词匹配", false, false, false},
	"ADMIN_QQ_IDS":                         {"允许使用管理员工具的 QQ 号，多个号码以英文逗号分隔", false, false, false},
	"SILENT_IGNORE_USER_IDS":               {"完全静默屏蔽的 QQ 号（如 QQ 邮箱官方号），其消息、戳一戳与文件上传通知在入口被直接丢弃：不回复、不记录；多个号码以英文逗号分隔，可用 platform:ID 限定平台", false, false, false},
	"ADMIN_COMMAND_PREFIX":                 {"管理员消息指令前缀（默认 /，如 execute）", false, false, false},
	"ENABLE_RUNTIME_STATUS_COMMAND":        {"输出 FrostAgent 默认运行信息（#fa，默认开启）", false, false, false},
	"ENABLE_REPLY_IN_GROUP_MSG":            {"群聊回复时是否引用原消息", false, false, false},
	"ENABLE_QUOTE_TRACE":                   {"是否追溯收到消息的引用链（默认开启）", false, false, false},
	"QUOTE_TRACE_DEPTH":                    {"引用追溯深度（1~10，默认 5）", false, false, false},
	"BOT_LOOP_USER_IDS":                    {"管理员标记的 Bot 用户 ID，逗号分隔；可用 platform:ID 限定平台", false, false, false},
	"BOT_LOOP_ENABLED":                     {"启用 Bot 连续对话防循环；关闭后保留已标记 BotID", false, false, false},
	"BOT_LOOP_MAX_TURNS":                   {"每个标记 Bot 在未标记用户明确唤醒之间的最多对话轮数", false, false, false},
	"BOT_LOOP_MODE":                        {"超限处理：hard 静默丢弃，soft 注入静默建议", false, false, false},
	"PROACTIVE_REPLY_PROBABILITY":          {"主动回复触发概率（0.01~1.00，0 为关闭）", false, false, false},
	"ENABLE_PROACTIVE_REPLY":               {"是否启用主动回复", false, false, false},
	"PROACTIVE_REPLY_GROUP_WHITELIST":      {"主动回复允许的群号白名单，多个群号以英文逗号分隔", false, false, false},
	proactive.EnvGroupProbabilities:        {"各群主动回复概率覆盖（JSON 对象，未配置的群使用统一概率）", false, false, false},
	"ENABLE_PROACTIVE_REPLY_WHITELIST":     {"是否启用主动回复群聊白名单模式", false, false, false},
	"ENABLE_GROUP_COMPACT_WHITELIST":       {"是否启用群聊压缩白名单模式（开启后仅白名单群触发群聊 compact）", false, false, false},
	"GROUP_COMPACT_WHITELIST":              {"群聊压缩允许的群号白名单，多个群号以英文逗号分隔", false, false, false},
	"STICKER_ACTIVITY":                     {"表情包使用积极度（0 禁用，1~10 对应每 50~5 个轮次）", false, false, false},
	"STICKER_ACTIVITY_MODE":                {"表情包积极度计数模式（bot_turns / all_messages）", false, false, false},
	"ENABLE_STICKER_CONFIRM":               {"返回表情包的具体描述，Bot 的返回表情包行为将会更精准，但会降低响应速度。", false, false, false},
	"GROUP_COMPACT_BUFFER_SIZE":            {"群聊和私聊 running compact 的消息批量阈值", false, true, false},
	"GROUP_COMPACT_MAX_BUFFER_SIZE":        {"群聊 running compact 最大缓冲消息数量", false, true, false},
	"GROUP_COMPACT_MIN_INTERVAL":           {"同一群聊或私聊 running compact 最小触发间隔（如 30s）", false, true, false},
	"GROUP_RAW_CONTEXT_MAX_CHARS":          {"群聊未压缩原消息临时上下文的最大字符数（默认 12000）", false, false, false},
	"MEMORY_EXTRACT_BATCH_MIN":             {"自动记忆提取的最小累计轮数", false, false, false},
	"MEMORY_EXTRACT_BATCH_MAX":             {"自动记忆提取的最大累计轮数", false, false, false},
	"ONEBOT_ACTION_TIMEOUT":                {"OneBot API 动作确认超时时间（默认 10s）", false, false, false},
	"BILLING_ENABLED":                      {"是否启用 Alcyone 计费", false, true, false},
	"BILLING_HIDE_RECEIPT":                 {"隐藏每轮消费明细、余额和输入输出 Token，但仍照常计费", false, true, false},
	"ALCYONE_BASE_URL":                     {"Alcyone 计费服务地址，保存时会更新管理面的计费客户端", false, true, false},
	"ALCYONE_SERVICE_TOKEN":                {"Alcyone 计费服务通信 Token，保存时会更新管理面的计费客户端", true, true, false},
	"ALCYONE_TIMEOUT":                      {"计费请求超时时间，保存时会更新管理面的计费客户端", false, true, false},
	"SANDBOX_ENABLED":                      {"是否启用隔离命令执行", false, false, false},
	"SANDBOX_ALLOW_NETWORK":                {"是否允许沙箱内命令访问公网（内网与云元数据地址仍被禁止）", false, false, false},
	"SANDBOX_BASE_URL":                     {"Sandbox Gateway 地址。应用 SQL 全局设置时会发布新的沙箱配置快照。独立文件模式下，单项写入仅更新文件和进程环境，运行中的沙箱继续使用原快照，直到下次发布。", false, false, false},
	"SANDBOX_AUTH_TOKEN":                   {"Sandbox Gateway 认证 Token。应用 SQL 全局设置时会发布新的沙箱配置快照。独立文件模式下，单项写入仅更新文件和进程环境，运行中的沙箱继续使用原快照，直到下次发布。", true, false, false},
	"SANDBOX_SESSION_NAMESPACE":            {"Sandbox 会话基础命名空间。应用 SQL 全局设置时会发布新的沙箱配置快照。独立文件模式下，单项写入仅更新文件和进程环境，运行中的沙箱继续使用原快照，直到下次发布。", false, false, false},
	"CONTROL_TOKEN":                        {"HTTP 管理面认证 Token，后续管理请求使用新令牌", true, false, false},
	"MCP_ENFORCE_LOCAL_TOKEN":              {"兼容字段，已停用；所有 HTTP 管理请求始终要求 Token", false, false, false},
	"BILLING_MAX_OUTPUT_TOKENS":            {"计费预扣款最大预留输出 Token", false, true, false},
	"BILLING_SAFETY_MULTIPLIER":            {"计费预扣款输入 Token 安全倍率", false, true, false},
	"BILLING_PROMPT_PRICE_PER_MILLION":     {"每百万输入 Token 的计费价格", false, true, false},
	"BILLING_COMPLETION_PRICE_PER_MILLION": {"每百万输出 Token 的计费价格", false, true, false},
	"ENABLE_EMBEDDING":                     {"启用记忆向量检索", false, true, false},
	"MEMORY_REFLECTION_TIMEOUT":            {"记忆反思独立超时时间", false, true, false},
	"SECURITY_GATEWAY_TIMEOUT":             {"安全审查网关独立超时时间，保存全局值时也会更新管理面的审查超时", false, true, false},
	"SECURITY_CLASSIFIER_TIMEOUT":          {"安全审查分类器独立超时时间，保存全局值时也会更新管理面的兼容审查超时", false, true, false},
	"AGENT_MAX_ITERATIONS":                 {"智能体单次处理允许的最大迭代轮数（默认 35）", false, true, false},
	"ACTIONSCAT_ENABLED":                   {"是否启用 ActionsCat（默认开启，关闭后隐藏全部工具并拒绝调用）", false, false, false},
	"ACTIONSCAT_ENDPOINT":                  {"ActionsCat 核心服务地址", false, false, false},
	"ACTIONSCAT_MANAGEMENT_TOKEN":          {"ActionsCat 管理 API 认证 Token", true, false, false},
	"ACTIONSCAT_DISPATCH_TOKEN":            {"ActionsCat 事件调度 Token（可选，默认复用管理 Token）", true, false, false},
}

var retiredGlobalSettingKeys = sync.OnceValue(func() map[string]string {
	// Storage validates the same embedded guides before serving settings.
	aliases, _ := storage.LegacySettingAliases("global")
	return aliases
})

// IsManagedKey reserves active settings and their retired global names so
// neither can be introduced into additional process environment.
func IsManagedKey(key string) bool {
	key = strings.ToUpper(key)
	_, known := knownEnvVars[key]
	_, retired := retiredGlobalSettingKeys()[key]
	return known || retired
}

// ExportableValueKeys lists classified non-secret setting values. Unknown
// keys remain blank in setting.json until explicitly classified.
func ExportableValueKeys() map[string]bool {
	keys := make(map[string]bool)
	for key, entry := range knownEnvVars {
		if !entry.IsSecret && key != "DIALOGUE_PATH" && key != "BRAIN_PATH" &&
			key != "ONEBOT_WS_PATH" {
			keys[key] = true
		}
	}
	return keys
}

// SandboxManager propagates atomic Control Plane sandbox configuration updates.
type SandboxManager interface {
	ApplySnapshot(cfg sandbox.Config)
	SetEnabled(enabled bool)
	RefreshEnabled(load func() bool)
	SetAllowNetwork(allow bool)
	RefreshAllowNetwork(load func() bool)
	SyncNetworkPolicy(ctx context.Context) error
	Get() sandbox.Config
}

var (
	processInitialEnv     map[string]string
	processInitialEnvOnce sync.Once
)

func init() {
	CaptureInitialEnv()
}

// CaptureInitialEnv snapshots environment values before a dotenv file is loaded.
func CaptureInitialEnv() {
	processInitialEnvOnce.Do(func() {
		processInitialEnv = make(map[string]string)
		for _, env := range os.Environ() {
			if key, value, ok := strings.Cut(env, "="); ok {
				processInitialEnv[key] = value
			}
		}
	})
}

// Service implements frostagent.v1.SettingsServiceHandler.
type Service struct {
	storageBackend            string
	validateEmbedding         func(context.Context) error
	validateEmbeddingReadOnly func(context.Context) error
	envPath                   string
	config, global            *instanceconfig.Store
	sandboxManager            SandboxManager
	externalOverrides         map[string]string
	mu                        sync.Mutex
}

func NewScoped(c, g *instanceconfig.Store, sandboxManager SandboxManager) *Service {
	return &Service{config: c, global: g, sandboxManager: sandboxManager}
}

func (s *Service) SetEmbeddingStorage(backend string, validate func(context.Context) error, readOnly ...func(context.Context) error) {
	if len(readOnly) > 0 {
		s.validateEmbeddingReadOnly = readOnly[0]
	}
	s.storageBackend = backend
	s.validateEmbedding = validate
}

func (s *Service) validateEmbeddingUpdate(ctx context.Context, key, value string) error {
	if key == "ENABLE_EMBEDDING" && value == "true" && s.validateEmbedding != nil {
		return s.validateEmbedding(ctx)
	}
	return nil
}

// SetSandboxConfigManager wires the shared sandbox configuration manager.
func (s *Service) SetSandboxConfigManager(manager SandboxManager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sandboxManager = manager
}

// SetExternalOverrideForTest explicitly registers a process-level override.
func (s *Service) SetExternalOverrideForTest(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.externalOverrides == nil {
		s.externalOverrides = make(map[string]string)
	}
	s.externalOverrides[key] = value
}

func (s *Service) store(k string) *instanceconfig.Store {
	if instanceconfig.GlobalKeys[k] && s.global != nil {
		return s.global
	}
	if instanceconfig.SharedKeys[k] && s.config == nil && s.global != nil {
		return s.global
	}
	return s.config
}

// New creates a new SettingsService and tightens permissions on existing .env.
// If tightening permissions on an existing file fails, New returns an error (fail-closed).
func New(envPath string) (*Service, error) {
	if envPath == "" {
		envPath = ".env"
	}
	s := &Service{envPath: envPath, externalOverrides: make(map[string]string)}
	if err := s.hardenPermissions(); err != nil {
		return nil, fmt.Errorf("harden .env permissions: %w", err)
	}
	s.initExternalOverrides()
	return s, nil
}

func (s *Service) initExternalOverrides() {
	var fileEnv map[string]string
	if data, err := os.ReadFile(s.envPath); err == nil {
		fileEnv, _ = godotenv.Unmarshal(string(data))
	}
	maps.Copy(s.externalOverrides, processInitialEnv)
	for _, env := range os.Environ() {
		if key, value, ok := strings.Cut(env, "="); ok {
			fileValue, inFile := fileEnv[key]
			if !inFile || value != fileValue {
				s.externalOverrides[key] = value
			}
		}
	}
}

func (s *Service) hardenPermissions() error {
	fi, err := os.Stat(s.envPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory, not a regular file", s.envPath)
	}
	return os.Chmod(s.envPath, 0600)
}

// ListEnvVars returns all known env vars with their current values.
func (s *Service) ListEnvVars(
	ctx context.Context,
	req *connect.Request[v1.ListEnvVarsRequest],
) (*connect.Response[v1.ListEnvVarsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.databaseStateError(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	var vars []*v1.EnvVar
	// Go map iteration order is random; sort so the settings UI stays stable.
	for _, key := range slices.Sorted(maps.Keys(knownEnvVars)) {
		meta := knownEnvVars[key]
		if !configScopeAllows(req.Msg.Scope, key) || key == balancequery.ConfigKey && !req.Msg.RedactSecrets && req.Msg.Scope == "" {
			continue
		}
		val := os.Getenv(key)
		inherited := false
		if s.config != nil {
			if key == "DIALOGUE_PATH" || key == "BRAIN_PATH" || key == "ONEBOT_WS_PATH" {
				continue
			}
			targetStore := s.store(key)
			if targetStore != nil {
				val = targetStore.Get(key)
			}
			if instanceconfig.SharedKeys[key] && strings.TrimSpace(val) == "" && s.global != nil {
				val = s.global.Get(key)
				inherited = strings.TrimSpace(val) != ""
			}
		} else if s.global != nil {
			val = s.global.Get(key)
		}
		configured := meta.IsSecret && val != ""
		source := s.configSource(key, val, inherited)
		if (req.Msg.RedactSecrets || req.Msg.Scope != "") && meta.IsSecret {
			val = ""
		}
		vars = append(vars, &v1.EnvVar{
			SecretConfigured: configured, Source: source,
			Key:         key,
			Value:       val,
			IsSecret:    meta.IsSecret,
			ResetHint:   s.resetHint(key),
			IsInherited: inherited,
		})
	}
	sort.Slice(vars, func(i, j int) bool { return vars[i].Key < vars[j].Key })
	return connect.NewResponse(&v1.ListEnvVarsResponse{EnvVars: vars, StorageBackend: s.storageBackend}), nil
}

// UpdateEnvVar updates a single env var in the .env file.
func (s *Service) UpdateEnvVar(
	ctx context.Context,
	req *connect.Request[v1.UpdateEnvVarRequest],
) (*connect.Response[v1.UpdateEnvVarResponse], error) {
	if err := s.databaseStateError(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	key := strings.TrimSpace(req.Msg.GetKey())
	value := req.Msg.GetValue()

	if err := validateUpdate(key, value); err != nil {
		return connect.NewResponse(&v1.UpdateEnvVarResponse{Error: err.Error()}), nil
	}
	if err := s.validateEmbeddingUpdate(ctx, key, value); err != nil {
		return connect.NewResponse(&v1.UpdateEnvVarResponse{Error: err.Error()}), nil
	}
	if err := s.validateConnectionChanges(map[string]*string{key: &value}); err != nil {
		return connect.NewResponse(&v1.UpdateEnvVarResponse{Error: err.Error()}), nil
	}

	if s.config != nil || s.global != nil {
		targetStore := s.store(key)
		if targetStore != nil {
			err := targetStore.Update(key, value, false)
			res := &v1.UpdateEnvVarResponse{Success: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else if err := s.refreshSandboxFlag(ctx, key); err != nil {
				res.Success = false
				res.Error = err.Error()
			}
			response := connect.NewResponse(res)
			if errors.Is(err, instanceconfig.ErrOutcomeUnknown) {
				response.Header().Set(WriteStateHeader, "unknown")
			}
			return response, nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.atomicWriteEnv(key, value); err != nil {
		return connect.NewResponse(&v1.UpdateEnvVarResponse{
			Success: false,
			Error:   err.Error(),
		}), nil
	}

	// Immediately set in-process so it takes effect for the current run.
	if err := os.Setenv(key, value); err != nil {
		return connect.NewResponse(&v1.UpdateEnvVarResponse{
			Success: false,
			Error:   fmt.Sprintf("set in-process environment variable %q: %v", key, err),
		}), nil
	}
	delete(s.externalOverrides, key)
	if s.sandboxManager != nil {
		switch key {
		case "SANDBOX_ENABLED":
			s.sandboxManager.SetEnabled(sandbox.ParseBool(value, false))
		case "SANDBOX_ALLOW_NETWORK":
			s.sandboxManager.SetAllowNetwork(sandbox.ParseBool(value, false))
			if err := s.sandboxManager.SyncNetworkPolicy(ctx); err != nil {
				return connect.NewResponse(&v1.UpdateEnvVarResponse{Error: networkSyncFailure(err)}), nil
			}
		}
	}

	return connect.NewResponse(&v1.UpdateEnvVarResponse{Success: true}), nil
}

// DeleteEnvVar removes a key from the .env file.
func (s *Service) DeleteEnvVar(
	ctx context.Context,
	req *connect.Request[v1.DeleteEnvVarRequest],
) (*connect.Response[v1.DeleteEnvVarResponse], error) {
	if err := s.databaseStateError(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	key := strings.TrimSpace(req.Msg.GetKey())
	if key == "" {
		return connect.NewResponse(&v1.DeleteEnvVarResponse{
			Success: false,
			Error:   "key is required",
		}), nil
	}

	if _, ok := knownEnvVars[key]; !ok {
		return connect.NewResponse(&v1.DeleteEnvVarResponse{
			Success: false,
			Error:   fmt.Sprintf("key %q is not in the allowed environment variables list", key),
		}), nil
	}
	if err := s.validateConnectionChanges(map[string]*string{key: nil}); err != nil {
		return connect.NewResponse(&v1.DeleteEnvVarResponse{Error: err.Error()}), nil
	}

	if s.config != nil || s.global != nil {
		targetStore := s.store(key)
		if targetStore != nil {
			err := targetStore.Update(key, "", true)
			res := &v1.DeleteEnvVarResponse{Success: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else if err := s.refreshSandboxFlag(ctx, key); err != nil {
				res.Success = false
				res.Error = err.Error()
			}
			response := connect.NewResponse(res)
			if errors.Is(err, instanceconfig.ErrOutcomeUnknown) {
				response.Header().Set(WriteStateHeader, "unknown")
			}
			return response, nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.removeKeyFromEnv(key); err != nil {
		return connect.NewResponse(&v1.DeleteEnvVarResponse{
			Success: false,
			Error:   err.Error(),
		}), nil
	}

	if err := os.Unsetenv(key); err != nil {
		return connect.NewResponse(&v1.DeleteEnvVarResponse{
			Success: false,
			Error:   fmt.Sprintf("unset in-process environment variable %q: %v", key, err),
		}), nil
	}
	delete(s.externalOverrides, key)
	if s.sandboxManager != nil {
		switch key {
		case "SANDBOX_ENABLED":
			s.sandboxManager.SetEnabled(false)
		case "SANDBOX_ALLOW_NETWORK":
			s.sandboxManager.SetAllowNetwork(false)
			if err := s.sandboxManager.SyncNetworkPolicy(ctx); err != nil {
				return connect.NewResponse(&v1.DeleteEnvVarResponse{Error: networkSyncFailure(err)}), nil
			}
		}
	}

	return connect.NewResponse(&v1.DeleteEnvVarResponse{Success: true}), nil
}

// GetRawEnvFile returns the raw content of the .env file.
func (s *Service) GetRawEnvFile(
	ctx context.Context,
	req *connect.Request[v1.GetRawEnvFileRequest],
) (*connect.Response[v1.GetRawEnvFileResponse], error) {
	if s.config != nil {
		raw, err := s.config.Raw()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		return connect.NewResponse(&v1.GetRawEnvFileResponse{Content: raw}), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.envPath)
	if err != nil {
		if os.IsNotExist(err) {
			return connect.NewResponse(&v1.GetRawEnvFileResponse{Content: ""}), nil
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read .env: %w", err))
	}
	return connect.NewResponse(&v1.GetRawEnvFileResponse{Content: string(data)}), nil
}

// UpdateRawEnvFile overwrites the selected environment file.
func (s *Service) UpdateRawEnvFile(
	ctx context.Context,
	req *connect.Request[v1.UpdateRawEnvFileRequest],
) (*connect.Response[v1.UpdateRawEnvFileResponse], error) {
	content := req.Msg.GetContent()

	if s.config != nil {
		err := s.config.Replace(content)
		res := &v1.UpdateRawEnvFileResponse{Success: err == nil}
		if err != nil {
			res.Error = err.Error()
		}
		return connect.NewResponse(res), nil
	}
	newEnv, err := godotenv.Unmarshal(content)
	if err != nil {
		return connect.NewResponse(&v1.UpdateRawEnvFileResponse{
			Success: false,
			Error:   fmt.Sprintf("parse .env content: %v", err),
		}), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldEnv map[string]string
	if oldData, readErr := os.ReadFile(s.envPath); readErr == nil {
		oldEnv, _ = godotenv.Unmarshal(string(oldData))
	}

	if err := writeEnvAtomic(s.envPath, []byte(content)); err != nil {
		return connect.NewResponse(&v1.UpdateRawEnvFileResponse{
			Success: false,
			Error:   err.Error(),
		}), nil
	}
	for key := range oldEnv {
		if _, exists := newEnv[key]; !exists {
			if _, overridden := s.externalOverrides[key]; !overridden {
				_ = os.Unsetenv(key)
			}
		}
	}
	for key, value := range newEnv {
		if _, overridden := s.externalOverrides[key]; !overridden {
			_ = os.Setenv(key, value)
		}
	}
	if s.sandboxManager != nil {
		s.sandboxManager.ApplySnapshot(s.computeEffectiveSandboxConfig(newEnv))
		if err := s.sandboxManager.SyncNetworkPolicy(ctx); err != nil {
			return connect.NewResponse(&v1.UpdateRawEnvFileResponse{Error: networkSyncFailure(err)}), nil
		}
	}

	return connect.NewResponse(&v1.UpdateRawEnvFileResponse{Success: true}), nil
}

func (s *Service) computeEffectiveSandboxConfig(newEnv map[string]string) sandbox.Config {
	effective := make(map[string]string)
	for _, key := range []string{
		"SANDBOX_ENABLED",
		"SANDBOX_ALLOW_NETWORK",
		"SANDBOX_BASE_URL",
		"SANDBOX_AUTH_TOKEN",
		"SANDBOX_SESSION_NAMESPACE",
	} {
		if value, overridden := s.externalOverrides[key]; overridden {
			effective[key] = value
		} else if value, exists := newEnv[key]; exists {
			effective[key] = value
		} else {
			effective[key] = os.Getenv(key)
		}
	}
	return sandbox.LoadConfigFromMap(effective)
}

// formatEnvEntry shares the audited serialization with instance configuration stores.
var formatEnvEntry = instanceconfig.FormatEnvEntry

// atomicWriteEnv updates or appends a key=value line in the .env file atomically
// using statement-aware dotenv semantics.
func (s *Service) atomicWriteEnv(key, value string) error {
	content, err := os.ReadFile(s.envPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read .env: %w", err)
	}

	raw, err := instanceconfig.MutateEnv(string(content), key, value, false)
	if err != nil {
		return err
	}
	return writeEnvAtomic(s.envPath, []byte(raw))
}

// removeKeyFromEnv removes all occurrences of a key from the .env file atomically.
func (s *Service) removeKeyFromEnv(key string) error {
	content, err := os.ReadFile(s.envPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read .env: %w", err)
	}

	raw, err := instanceconfig.MutateEnv(string(content), key, "", true)
	if err != nil {
		return err
	}
	return writeEnvAtomic(s.envPath, []byte(raw))
}

// commitEnvFile atomically renames tmpPath to targetPath.
// On POSIX systems, rename failure is treated as fatal to preserve atomic guarantees and
// avoid truncating the destination. On Windows development environments, best-effort
// copy is used if rename fails due to platform-specific file locking.
func commitEnvFile(tmpPath, targetPath string) error {
	if err := os.Rename(tmpPath, targetPath); err != nil {
		if runtime.GOOS == "windows" {
			if copyErr := copyFile(tmpPath, targetPath); copyErr != nil {
				return fmt.Errorf("rename .env: %w (windows fallback copy failed: %v)", err, copyErr)
			}
			return nil
		}
		return fmt.Errorf("atomic rename .env: %w", err)
	}
	return nil
}

// writeEnvAtomic writes data to a unique temp file in the same directory,
// enforces 0600 on the temp file prior to commit, and commits via atomic rename.
func writeEnvAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".env.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	// Enforce 0600 on the temp file before writing and committing
	if err := tmpFile.Chmod(0600); err != nil {
		return fmt.Errorf("chmod temp file 0600: %w", err)
	}

	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	return commitEnvFile(tmpPath, path)
}

// copyFile copies a file from src to dst. Used only as a fallback on Windows development environments.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0600)
}

// UpdateEnvVars validates the whole draft before writing. The instance gateway
// applies the resulting runtime and listener changes once after this RPC.
func (s *Service) UpdateEnvVars(ctx context.Context, req *connect.Request[v1.UpdateEnvVarsRequest]) (*connect.Response[v1.UpdateEnvVarsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateEnvVarsLocked(ctx, req)
}

func (s *Service) updateEnvVarsLocked(ctx context.Context, req *connect.Request[v1.UpdateEnvVarsRequest]) (*connect.Response[v1.UpdateEnvVarsResponse], error) {
	type change struct {
		key, value, previous string
		clear, existed       bool
		store                *instanceconfig.Store
	}
	changes := make([]change, 0, len(req.Msg.Updates)+len(req.Msg.ClearKeys))
	seen := make(map[string]bool)
	failure := func(err error) *connect.Response[v1.UpdateEnvVarsResponse] {
		state := "failed"
		if errors.Is(err, instanceconfig.ErrOutcomeUnknown) {
			state = "unknown"
		}
		response := connect.NewResponse(&v1.UpdateEnvVarsResponse{Error: err.Error(), State: state})
		response.Header().Set(WriteStateHeader, state)
		return response
	}
	validationFailure := func(err error) *connect.Response[v1.UpdateEnvVarsResponse] {
		response := failure(err)
		response.Msg.Errors = []*v1.ConfigValidationError{{Message: response.Msg.Error}}
		return response
	}
	if len(req.Msg.Updates)+len(req.Msg.ClearKeys) > len(knownEnvVars) {
		return failure(errors.New("too many setting changes")), nil
	}
	if err := s.databaseStateError(); err != nil {
		return failure(err), nil
	}
	add := func(key, value string, clear bool) error {
		key = strings.TrimSpace(key)
		meta, ok := knownEnvVars[key]
		if !ok {
			return fmt.Errorf("key %q is not in the allowed environment variables list", key)
		}
		if !configScopeAllows(req.Msg.Scope, key) {
			return fmt.Errorf("setting %q is outside selected scope", key)
		}
		if req.Msg.Scope != "" && meta.IsSecret && !req.Msg.SecretInput {
			return fmt.Errorf("setting %q requires config secret", key)
		}
		if req.Msg.Scope != "" && !meta.IsSecret && req.Msg.SecretInput {
			return fmt.Errorf("setting %q is not secret", key)
		}
		if seen[key] {
			return fmt.Errorf("duplicate setting %q", key)
		}
		if !clear {
			if err := validateUpdate(key, value); err != nil {
				return err
			}
			if key == "ENABLE_EMBEDDING" && value == "true" && s.validateEmbeddingReadOnly != nil {
				if err := s.validateEmbeddingReadOnly(ctx); err != nil {
					return err
				}
			}
		}
		store := s.store(key)
		if store == nil {
			return errors.New("batch updates require scoped settings")
		}
		previous, existed := store.Snapshot()[key]
		changes = append(changes, change{key: key, value: value, clear: clear, store: store, previous: previous, existed: existed})
		seen[key] = true
		return nil
	}
	validationErrors := []*v1.ConfigValidationError{}
	for _, update := range req.Msg.Updates {
		if err := add(update.GetKey(), update.GetValue(), false); err != nil {
			validationErrors = append(validationErrors, &v1.ConfigValidationError{Key: update.GetKey(), Message: err.Error()})
		}
	}
	for _, key := range req.Msg.ClearKeys {
		if err := add(key, "", true); err != nil {
			validationErrors = append(validationErrors, &v1.ConfigValidationError{Key: key, Message: err.Error()})
		}
	}
	if len(validationErrors) > 0 {
		return connect.NewResponse(&v1.UpdateEnvVarsResponse{Error: "configuration validation failed", Errors: validationErrors}), nil
	}
	connectionChanges := make(map[string]*string, len(changes))
	for _, change := range changes {
		if change.clear {
			connectionChanges[change.key] = nil
		} else {
			value := change.value
			connectionChanges[change.key] = &value
		}
	}
	if err := s.validateConnectionChanges(connectionChanges); err != nil {
		return validationFailure(err), nil
	}
	if err := s.validateSandboxCandidate(connectionChanges); err != nil {
		return validationFailure(err), nil
	}
	if err := s.validateListenerChanges(connectionChanges); err != nil {
		return validationFailure(err), nil
	}
	diff := []*v1.ConfigChange{}
	for _, change := range changes {
		if change.clear && !change.existed || !change.clear && change.existed && change.previous == change.value {
			continue
		}
		item := &v1.ConfigChange{Key: change.key, Before: change.previous, After: change.value, Removed: change.clear, Secret: knownEnvVars[change.key].IsSecret, ConfiguredBefore: change.previous != "", ConfiguredAfter: !change.clear && change.value != ""}
		if item.Secret {
			item.Before = ""
			item.After = ""
		}
		diff = append(diff, item)
	}
	if req.Msg.DryRun {
		return connect.NewResponse(&v1.UpdateEnvVarsResponse{Success: true, State: "validated", Changes: diff}), nil
	}
	for _, change := range changes {
		if !change.clear {
			if err := s.validateEmbeddingUpdate(ctx, change.key, change.value); err != nil {
				return failure(err), nil
			}
		}
	}
	databaseChanges := make([]instanceconfig.DatabaseChange, 0, len(changes))
	hasDatabase := false
	for _, change := range changes {
		hasDatabase = hasDatabase || change.store.IsDatabase()
		databaseChanges = append(databaseChanges, instanceconfig.DatabaseChange{Store: change.store, Key: change.key, Value: change.value, Clear: change.clear})
	}
	if hasDatabase {
		if err := instanceconfig.ApplyDatabaseChanges(ctx, databaseChanges); err != nil {
			return failure(err), nil
		}
	} else {
		for index, change := range changes {
			err := ctx.Err()
			if err == nil {
				err = change.store.Update(change.key, change.value, change.clear)
			}
			if err != nil {
				for _, previous := range changes[:index] {
					err = errors.Join(err, previous.store.Update(previous.key, previous.previous, !previous.existed))
				}
				return failure(err), nil
			}
		}
	}
	// The manager applies the full committed snapshot, including the endpoint
	// and owner. Refreshing individual flags first would use the old destination.
	// Keep the inline path for standalone callers and same-value sync retries.
	if seen["SANDBOX_ENABLED"] || seen["SANDBOX_ALLOW_NETWORK"] {
		globalBefore, managed := ctx.Value(managedGlobalApplyKey{}).(map[string]string)
		if !managed || s.global == nil || maps.Equal(globalBefore, s.global.Snapshot()) {
			for _, key := range []string{"SANDBOX_ENABLED", "SANDBOX_ALLOW_NETWORK"} {
				if seen[key] {
					if err := s.refreshSandboxFlag(ctx, key); err != nil {
						return failure(err), nil
					}
				}
			}
		}
	}
	return connect.NewResponse(&v1.UpdateEnvVarsResponse{Success: true, State: "applied", Changes: diff}), nil
}

func (s *Service) databaseStateError() error {
	for _, store := range []*instanceconfig.Store{s.config, s.global} {
		if store.IsDatabase() {
			if err := store.Error(); err != nil {
				return err
			}
		}
	}
	return nil
}

// refreshSandboxFlag republishes a live sandbox flag from its authoritative store.
// The gateway is told about every change of the network switch; turning it off
// makes the gateway destroy all public workers. The stored value is kept if that
// fails, so new commands are isolated, but the failure is reported instead of
// claiming the access was revoked.
func (s *Service) refreshSandboxFlag(ctx context.Context, key string) error {
	if s.sandboxManager == nil {
		return nil
	}
	load := func() bool { return sandbox.ParseBool(s.store(key).Get(key), false) }
	switch key {
	case "SANDBOX_ENABLED":
		s.sandboxManager.RefreshEnabled(load)
	case "SANDBOX_ALLOW_NETWORK":
		s.sandboxManager.RefreshAllowNetwork(load)
		if err := s.sandboxManager.SyncNetworkPolicy(ctx); err != nil {
			return errors.New(networkSyncFailure(err))
		}
	}
	return nil
}

func networkSyncFailure(err error) string {
	if errors.Is(err, sandbox.ErrSharedOwner) {
		return sandboxConfigError(sandbox.ErrSharedOwner).Error()
	}
	// Gateway errors can include a URL with credentials or an untrusted body.
	return "沙箱联网开关已保存，但同步到沙箱网关失败（关闭联网时已有沙箱的联网权限可能尚未回收），请检查网关配置及可用性"
}

func validateUpdate(key, value string) error {
	if key == chathistory.PrivateEnabledKey && value != "" && value != "true" && value != "false" {
		return errors.New("私聊原文持久化开关必须为 true 或 false")
	}
	if key == chathistory.GroupWhitelistKey {
		return chathistory.ValidateWhitelist(value)
	}
	if key == "BOT_LOOP_ENABLED" && value != "" && value != "true" && value != "false" {
		return errors.New("Bot 防循环开关必须为 true 或 false")
	}
	if key == qqextend.TargetGroupsKey {
		_, err := qqextend.ParseTargetGroups(value)
		return err
	}
	if key == qqextend.TargetUsersKey {
		_, err := qqextend.ParseTargetUsers(value)
		return err
	}
	if key == proactive.AwarenessInterval {
		if _, _, err := proactive.ParseAwarenessInterval(value); err != nil {
			return err
		}
	}
	if (key == proactive.AwarenessQuietHoursStart || key == proactive.AwarenessQuietHoursEnd) && strings.TrimSpace(value) != "" {
		if _, err := proactive.ParseAwarenessQuietTime(value); err != nil {
			return err
		}
	}
	if (key == proactive.AwarenessEnabled || key == proactive.AwarenessPrivateWhitelistEnabled || key == proactive.AwarenessGroupWhitelistEnabled || key == proactive.AwarenessQuietHoursEnabled) && value != "" && value != "true" && value != "false" {
		return errors.New("主动感知开关必须为 true 或 false")
	}
	if key == "ENABLE_MULTI_SEGMENT_REPLY" && value != "" && value != "true" && value != "false" {
		return errors.New("允许多段回复必须为 true 或 false")
	}
	if key == replyformat.LimitEnvKey && value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit < 0 || limit > replyformat.MaxSegmentLimit || strconv.Itoa(limit) != value {
			return fmt.Errorf("多段回复分段上限必须是 0 到 %d 的整数", replyformat.MaxSegmentLimit)
		}
	}
	if key == "" {
		return errors.New("key is required")
	}

	entry, ok := knownEnvVars[key]
	if !ok {
		return fmt.Errorf("key %q is not in the allowed environment variables list", key)
	}
	if key == "ENABLE_EMBEDDING" && value != "true" && value != "false" {
		return errors.New("启用 Embedding 必须为 true 或 false")
	}
	if key == "DISABLED_TOOLS" && value != "" {
		var disabled []string
		if json.Unmarshal([]byte(value), &disabled) != nil || strings.TrimSpace(value) == "null" {
			return errors.New("工具开关必须是工具名称的 JSON 数组")
		}
	}
	if key == richimage.ThemeModeKey {
		if _, err := richimage.ParseThemeMode(value); err != nil {
			return err
		}
	}
	if key == timesleep.TimeoutKey {
		if _, err := timesleep.Timeout(value); err != nil {
			return err
		}
	}
	if key == balancequery.ConfigKey && value != "" {
		var cfg balancequery.Config
		if json.Unmarshal([]byte(value), &cfg) != nil {
			return errors.New("额度查询配置无法解析")
		}
		if err := cfg.Validate(); err != nil {
			return err
		}
	}
	if key == proactive.EnvGroupProbabilities {
		if _, err := proactive.ParseGroupProbabilities(value); err != nil {
			return err
		}
	}

	if key == "ENABLE_THINKING_STATUS" && value != "" && value != "true" && value != "false" {
		return errors.New("展示思考状态必须为 true 或 false")
	}
	if key == "ENABLE_POKE" && value != "" && value != "true" && value != "false" {
		return errors.New("允许发送戳一戳行为必须为 true 或 false")
	}
	if key == "ENABLE_RUNTIME_STATUS_COMMAND" && value != "" && value != "true" && value != "false" {
		return errors.New("输出 FrostAgent 默认运行信息必须为 true 或 false")
	}
	if key == "ENABLE_STICKER_CONFIRM" && value != "" && value != "true" && value != "false" {
		return errors.New("表情包确认必须为 true 或 false")
	}
	if key == "POKE_COOLDOWN_SECONDS" && value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds < 0 || seconds > 86400 || strconv.Itoa(seconds) != value {
			return errors.New("戳一戳冷却时间必须是 0 到 86400 的整数秒")
		}
	}
	if key == "LOG_STORAGE_MIB" && strings.TrimSpace(value) != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 65536 {
			return fmt.Errorf("LOG_STORAGE_MIB 必须是 1 到 65536 之间的整数")
		}
	}
	if key == "MAX_CONTEXT_MESSAGES" {
		count, err := strconv.Atoi(value)
		if err != nil || count < 4 {
			return errors.New("保留消息条数必须是不小于 4 的整数")
		}
	}
	if key == "QUOTE_TRACE_DEPTH" {
		depth, err := strconv.Atoi(value)
		if err != nil || depth < 1 || depth > 10 || strconv.Itoa(depth) != value {
			return errors.New("引用追溯深度必须是 1 到 10 的整数")
		}
	}
	if key == "STICKER_ACTIVITY" {
		level, err := strconv.Atoi(value)
		if err != nil || level < 0 || level > 10 || strconv.Itoa(level) != value {
			return errors.New("表情包使用积极度必须是 0 到 10 的整数")
		}
	}

	if key == "STICKER_ACTIVITY_MODE" && value != "bot_turns" && value != "all_messages" {
		return errors.New("表情包积极度计数模式必须是 bot_turns 或 all_messages")
	}
	if value != "" {
		switch key {
		case "BILLING_PROMPT_PRICE_PER_MILLION", "BILLING_COMPLETION_PRICE_PER_MILLION":
			price, err := strconv.ParseInt(value, 10, 64)
			if err != nil || price < 0 {
				return errors.New("每百万 Token 价格必须是非负整数，100 单位＝1 雪花＝0.01 元")
			}
		case "BILLING_SAFETY_MULTIPLIER":
			multiplier, err := strconv.ParseFloat(value, 64)
			if err != nil || multiplier <= 0 || math.IsNaN(multiplier) || math.IsInf(multiplier, 0) {
				return errors.New("输入 Token 安全倍率必须是大于 0 的有限数值")
			}
		}
	}

	if strings.ContainsRune(value, 0) {
		return errors.New("value contains null byte (NUL) which cannot be represented in environment")
	}

	if !entry.AllowMultiline && strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("key %q does not allow multiline values or newlines", key)
	}

	return nil
}
