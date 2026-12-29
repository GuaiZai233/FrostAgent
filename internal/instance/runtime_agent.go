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
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storageusage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

type runtimeModels struct {
	client     *modelservice.Client
	usage      *tokenusage.Store
	vision     core.LLMProvider
	classifier *security.LLMClassifier
}

func newRuntimeModels(d *runtimeBuild) *runtimeModels {
	usage, err := tokenusage.New(d.db, d.instanceID, "")
	if err != nil {
		d.Scope.Log().Error(logs.SYSTEM, fmt.Sprintf("Token 用量无法读取，统计暂不可用: %v", err))
	}
	client := &modelservice.Client{}
	models := &runtimeModels{client: client, usage: usage, vision: client.Vision()}
	if d.enabled && d.securityController != nil {
		// Always install the classifier. Missing model service must fail closed.
		timeout := resolveSecurityGatewayTimeout(d.Scope, security.DefaultClassifierTimeout)
		models.classifier = security.NewLLMClassifier(client.Dialogue(timeout), modelservice.Name, timeout)
	}
	return models
}

func newRuntimeAgent(d *runtimeBuild, models *runtimeModels, mem *runtimeMemory, skills *skills.Module, backend sandbox.Backend, dispatcher *core.DefaultDispatcher) *llm.Engine {
	scope, db, instanceID := d.Scope, d.db, d.instanceID
	billingCfg := billing.LoadConfig(scope.Getenv)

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
		Provider:       models.client.Dialogue(120 * time.Second),
		VisionProvider: models.vision,
		MediaProvider:  models.client.Media(),
		TokenUsage:     models.usage,
		Models:         models.client,
		ModelName:      modelservice.Name,
		SessionManager: mem.sessions,
		Dispatcher:     dispatcher,
		StartedAt:      startedAt,
		Version:        version,
		MCPManager:     d.mcpManager,
		SkillPolicy:    skills,
		SandboxBackend: backend,
		// Subagent components
		SubagentProvider:      models.client.Subagent(),
		SubagentMaxIterations: positiveIntFromEnv(scope, "SUBAGENT_MAX_ITERATIONS", 0),
		SubagentRunTimeout:    durationFromEnv(scope, "SUBAGENT_RUN_TIMEOUT", llm.DefaultSubagentRunTimeout),
		Security:              d.securityController,
		InstanceID:            instanceID,
		// Billing components
		BillingClient: d.billingClient,
		BillingConfig: billingCfg,
		MemoryPolicy:  mem.Module,
		// Host services and compatibility views reference this same generation.
		MemoryReader:      mem.Reader,
		MemoryWriter:      mem.Writer,
		MemoryGateway:     mem.Gateway,
		MemoryCatalog:     mem.Catalog,
		MemoryReflections: mem.Reflections,
		GroupManager:      mem.Groups,
		GroupCompactor:    mem.compactor,
		GroupSummaryStore: mem.summaries,
		// Persona dialogue prompt
		DialoguePrompt:   dialoguePrompt,
		MemoryEmbeddings: mem.Embeddings,
		ToolHistory:      toolhistory.NewStore(db, instanceID),
		ChatHistory: chathistory.NewRecorder(chathistory.NewStore(db, instanceID), scope.Getenv,
			func(message string) { scope.Log().Warn(logs.SYSTEM, message) }),
	}
	scope.Log().InfoWithConsoleSummary(logs.SYSTEM, "✓ 智能体引擎初始化完成", "✓ 智能体引擎初始化完成")
	return engine
}

func initStorageUsage(d *runtimeBuild, engine *llm.Engine) {
	usage := storageusage.New(d.db, d.instanceID, filepath.Join(d.dir, "sticker"), filepath.Join(d.dir, "logs"), filepath.Join(d.dir, "session-checkpoints"))
	d.onClose("storage-usage", usage.Close)
	engine.StorageUsage = usage
}
