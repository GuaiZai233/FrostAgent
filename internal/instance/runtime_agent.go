package instance

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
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
		MemoryPolicy:  d.memory.Module,
		// Host services and compatibility views reference this same generation.
		MemoryReader:      d.memory.Reader,
		MemoryWriter:      d.memory.Writer,
		MemoryGateway:     d.memory.Gateway,
		MemoryCatalog:     d.memory.Catalog,
		MemoryReflections: d.memory.Reflections,
		GroupManager:      d.memory.Groups,
		GroupCompactor:    d.memory.compactor,
		GroupSummaryStore: d.memory.summaries,
		// Persona dialogue prompt
		DialoguePrompt:   dialoguePrompt,
		MemoryEmbeddings: d.memory.Embeddings,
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
