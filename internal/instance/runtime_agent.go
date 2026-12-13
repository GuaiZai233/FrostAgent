package instance

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/storageusage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

type runtimeModels struct {
	router     *modelrouter.Manager
	usage      *tokenusage.Store
	vision     core.LLMProvider
	classifier *security.LLMClassifier
}

func initModels(d RuntimeDependencies) (RuntimeContribution, error) {
	db, instanceID, scope, enabled := d.db, d.instanceID, d.scope, d.enabled
	routerManager := modelrouter.NewSQL(db, instanceID, scope)
	routerManager.EnableRuntimeFallback()
	if err := routerManager.LoadError(); err != nil {
		if enabled {
			return RuntimeContribution{}, err
		}
		scope.Log().Error(logs.SYSTEM, fmt.Sprintf("模型路由配置不可用，已进入未配置状态: %v", err))
	}
	tokenUsage, usageErr := tokenusage.New(db, instanceID, "")
	if usageErr != nil {
		scope.Log().Error(logs.SYSTEM, fmt.Sprintf("Token 用量无法读取，统计暂不可用: %v", usageErr))
	}
	routerManager.SetUsageStore(tokenUsage)
	models := &runtimeModels{router: routerManager, usage: tokenUsage,
		vision: routerManager.Provider(modelrouter.WorkloadVision, false, 120*time.Second)}
	if enabled && d.securityController != nil {
		timeout := resolveSecurityGatewayTimeout(scope, security.DefaultClassifierTimeout)
		provider := routerManager.Provider(modelrouter.WorkloadDialogue, false, timeout)
		models.classifier = security.NewLLMClassifier(provider, "model-router-security-gateway", timeout)
	}
	return RuntimeContribution{services: runtimeServices{models: models}}, nil
}

type runtimeMemory struct {
	store       *memory.Store
	reader      *memory.Reader
	writer      *memory.Writer
	gateway     *memory.Gateway
	catalog     *memory.CatalogStore
	reflections *memory.ReflectionManager
	embeddings  *memory.Embeddings
	groups      *memory.GroupManager
	compactor   *llm.GroupCompactor
	summaries   *groupsummary.Store
	sessions    *llm.SessionManager
}

func initMemory(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	db, instanceID, scope, dir := d.db, d.instanceID, d.scope, d.dir
	routerManager := d.models.router
	memoryProvider := routerManager.Provider(modelrouter.WorkloadMemoryExtract, false, 120*time.Second)
	memoryConfig := memory.DefaultConfig()
	memoryConfig.ReflectTimeout = durationFromEnv(scope,
		"MEMORY_REFLECTION_TIMEOUT",
		memoryConfig.ReflectTimeout,
	)
	reflectionProvider := routerManager.Provider(modelrouter.WorkloadReflection, false, memoryConfig.ReflectTimeout)
	store := memory.NewSQLStore(db, instanceID)
	groupManager := memory.NewSQLGroupManager(db, instanceID, scope)
	reader := memory.NewReader(store, 20)
	writer := memory.NewWriter(store)
	writer.Scope = scope
	writer.SetGroupManager(groupManager)
	writer.SetLLM(memoryProvider, "model-router-memory-extract")
	groupSummaryStore, err := groupsummary.NewSQLStore(db, instanceID)
	if err != nil {
		return c, err
	}
	sessionManager := llm.NewInactiveSessionManager(scope)
	sessionManager.SetGroupSummaryStore(groupSummaryStore)
	checkpoints := sessionstate.New(db, instanceID, filepath.Join(dir, "session-checkpoints"),
		func(message string) { scope.Log().Warn(logs.SYSTEM, message) })
	if err := sessionManager.EnablePersistence(checkpoints); err != nil {
		scope.Log().Warn(logs.SYSTEM, "会话快照恢复不完整，已恢复可读取的记录；请检查存储状态")
	}
	groupCompactBufferSize := positiveIntFromEnv(scope, "GROUP_COMPACT_BUFFER_SIZE", 20)
	groupCompactMaxBufferSize := positiveIntFromEnv(scope, "GROUP_COMPACT_MAX_BUFFER_SIZE", 0)
	groupCompactMinInterval := durationFromEnv(scope, "GROUP_COMPACT_MIN_INTERVAL", 30*time.Second)
	groupCompactor := llm.NewGroupCompactor(
		routerManager.Provider(modelrouter.WorkloadGroupCompact, false, 120*time.Second),
		groupSummaryStore,
		"model-router-group-compact",
		groupCompactBufferSize,
		groupCompactMinInterval,
	)
	groupCompactor.Scope = scope
	groupCompactor.SetGroupManager(groupManager)
	c.onClose(groupCompactor.StopTimers)
	groupCompactor.SetMemoryWriter(writer)
	if groupCompactMaxBufferSize > 0 {
		if groupCompactMaxBufferSize < groupCompactBufferSize {
			scope.Log().Warn(
				logs.SYSTEM,
				fmt.Sprintf(
					"GROUP_COMPACT_MAX_BUFFER_SIZE (%d) < GROUP_COMPACT_BUFFER_SIZE (%d)，已自动修正为 %d 以确保压缩能正常触发",
					groupCompactMaxBufferSize,
					groupCompactBufferSize,
					groupCompactBufferSize,
				),
			)
		}
		groupCompactor.SetMaxBufferSize(groupCompactMaxBufferSize)
	}
	// Gateway: conversation scope filtering
	gateway := memory.NewGateway()
	// Reflection: background, owner-isolated topic catalog generation
	catalog := memory.NewSQLCatalogStore(db, instanceID, memory.ScopePrivate, "", "")
	reflector := memory.NewReflector(
		store,
		catalog,
		reflectionProvider,
		"model-router-reflection",
		memoryConfig,
	)
	reflectionSummary := fmt.Sprintf("✓ 记忆反思独立超时: %s", memoryConfig.ReflectTimeout)
	scope.Log().InfoWithConsoleSummary(
		logs.SYSTEM,
		reflectionSummary,
		reflectionSummary,
	)
	reflector.Scope = scope
	reflections := memory.NewReflectionManager(reflector)
	reflections.Scope = scope

	m := &runtimeMemory{
		store: store, reader: reader, writer: writer, gateway: gateway, catalog: catalog,
		reflections: reflections, groups: groupManager, compactor: groupCompactor,
		summaries: groupSummaryStore, sessions: sessionManager,
	}
	if strings.EqualFold(scope.Getenv("ENABLE_EMBEDDING"), "true") {
		embeddings, err := memory.NewEmbeddings(scope, store, groupManager, routerManager, reflector)
		if err != nil {
			return c, err
		}
		m.embeddings = embeddings
		embeddings.BindWriter(writer)
	}
	compactSummary := fmt.Sprintf(
		"✓ 群聊 running compact 已启用 (buffer: %d, min interval: %s)",
		groupCompactBufferSize,
		groupCompactMinInterval,
	)
	scope.Log().InfoWithConsoleSummary(logs.SYSTEM, compactSummary, compactSummary)
	c.services.memory = m
	return c, nil
}

func initAgent(d RuntimeDependencies) (RuntimeContribution, error) {
	scope, db, instanceID := d.scope, d.db, d.instanceID
	router := d.models.router
	billingCfg := billing.LoadConfig(scope.Getenv)
	dispatcher := core.NewDefaultDispatcher()

	dialoguePrompt, err := dialogue.LoadPromptSQL(db, instanceID)
	if err != nil {
		scope.Log().Warn(logs.SYSTEM, fmt.Sprintf("加载人设预设对话失败: %v", err))
	}

	maxIterations := positiveIntFromEnv(scope, "AGENT_MAX_ITERATIONS", llm.DefaultMaxIterations)
	version := buildinfo.DisplayVersion()
	var startedAt time.Time
	if d.enabled {
		startedAt = time.Now()
	}
	engine := &llm.Engine{Scope: scope,
		MaxIterations:  maxIterations,
		Provider:       router.Provider(modelrouter.WorkloadDialogue, false, 120*time.Second),
		VisionProvider: d.models.vision,
		MediaProvider:  router.Provider(modelrouter.WorkloadMedia, false, 180*time.Second),
		TokenUsage:     d.models.usage,
		ModelRouter:    router,
		ModelName:      "model-router",
		SessionManager: d.memory.sessions,
		Dispatcher:     dispatcher,
		StartedAt:      startedAt,
		Version:        version,
		MCPManager:     d.mcpManager,
		Skills:         d.features.skills,
		SandboxBackend: d.features.sandbox,
		// Subagent components
		SubagentProvider:      router.Provider(modelrouter.WorkloadSubagent, false, 120*time.Second),
		SubagentMaxIterations: positiveIntFromEnv(scope, "SUBAGENT_MAX_ITERATIONS", 0),
		SubagentRunTimeout:    durationFromEnv(scope, "SUBAGENT_RUN_TIMEOUT", llm.DefaultSubagentRunTimeout),
		Security:              d.securityController,
		InstanceID:            instanceID,
		// Billing components
		BillingClient: d.billingClient,
		BillingConfig: billingCfg,
		// Memory components
		MemoryReader:      d.memory.reader,
		MemoryWriter:      d.memory.writer,
		MemoryGateway:     d.memory.gateway,
		MemoryCatalog:     d.memory.catalog,
		MemoryReflections: d.memory.reflections,
		GroupManager:      d.memory.groups,
		GroupCompactor:    d.memory.compactor,
		GroupSummaryStore: d.memory.summaries,
		// Persona dialogue prompt
		DialoguePrompt:   dialoguePrompt,
		MemoryEmbeddings: d.memory.embeddings,
		ToolHistory:      toolhistory.NewStore(db, instanceID),
		ChatHistory: chathistory.NewRecorder(chathistory.NewStore(db, instanceID), scope.Getenv,
			func(message string) { scope.Log().Warn(logs.SYSTEM, message) }),
	}
	scope.Log().InfoWithConsoleSummary(logs.SYSTEM, "✓ 智能体引擎初始化完成", "✓ 智能体引擎初始化完成")
	return RuntimeContribution{services: runtimeServices{engine: engine, dispatcher: dispatcher}}, nil
}

func initStorageUsage(d RuntimeDependencies) (RuntimeContribution, error) {
	usage := storageusage.New(d.db, d.instanceID, filepath.Join(d.dir, "sticker"), filepath.Join(d.dir, "logs"), filepath.Join(d.dir, "session-checkpoints"))
	var c RuntimeContribution
	c.services.usage = usage
	c.onClose(usage.Close)
	return c, nil
}
