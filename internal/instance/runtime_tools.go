package instance

import (
	"path/filepath"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox/codeinterpreter"
	skillservice "github.com/GuaiZai233/FrostAgent/internal/service/skills"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

type runtimeFeatures struct {
	sandbox sandbox.Backend
	actions *actionscat.Client
}

func initTools(d RuntimeDependencies) (RuntimeContribution, error) {
	manager, logger := d.sandboxManager, d.logger
	return initToolsWithSandbox(d, func(cfg sandbox.Config) sandbox.Backend {
		return codeinterpreter.New(cfg, codeinterpreter.WithLogger(logger),
			codeinterpreter.WithNetworkPolicy(func() bool { return manager.Get().AllowNetwork }))
	})
}

// Only the isolated client is replaceable. Host assembly always scopes the
// namespace, preserves the policy owner and shares the same DynamicBackend
// with the engine (including destination-bound imports and releases).
func initToolsWithSandbox(d RuntimeDependencies, factory sandbox.BackendFactory) (RuntimeContribution, error) {
	var c RuntimeContribution
	config, sandboxManager, instanceID := d.config, d.sandboxManager, d.instanceID
	balanceTool := tools.BalanceQueryTool(config.Get, func(endpointID string) (balancequery.ProviderCredential, error) {
		credential, err := d.models.router.EndpointCredential(endpointID)
		return balancequery.ProviderCredential{APIKey: credential.APIKey, BaseURL: credential.BaseURL}, err
	})
	c.tools = []llm.ToolExecutor{
		balanceTool, tools.SendMsgTool(), tools.QQTool(), tools.SendRichImageTool(config.Get),
		tools.StaySilentTool(), tools.TimeSleepTool(config.Get),
	}
	if d.securityController != nil {
		c.tools = append(c.tools, tools.NewBanUserTool(d.securityController))
	}

	var dynamicSandbox *sandbox.DynamicBackend
	if sandboxManager != nil {
		dynamicSandbox = sandbox.NewDynamicBackend(func() sandbox.Config {
			cfg := sandboxManager.Get()
			cfg.PolicyOwner = cfg.Owner()
			cfg.SessionNamespace = strings.TrimRight(cfg.SessionNamespace, "/") + "/" + instanceID
			return cfg
		}, factory)
		c.tools = append(c.tools, tools.ExecuteCommandTool(dynamicSandbox))
		// Sandbox file tools are subagent-only and never reach the main model.
		c.childTools = []llm.ToolExecutor{tools.SandboxReadFileTool(dynamicSandbox), tools.SandboxWriteFileTool(dynamicSandbox)}
	}
	// Always registered: the adapter reports a disabled or unhealthy sandbox
	// for each import instead of the model seeing an unknown tool.
	actions := actionscat.New(d.scope.Getenv)
	c.tools = append(c.tools, tools.ImportReceivedFileTool(), tools.ActionsCatTool(actions, d.scope))
	c.services.features = &runtimeFeatures{sandbox: sandboxBackend(dynamicSandbox), actions: actions}
	return c, nil
}

type runtimeStickers struct {
	store      *sticker.Store
	summarizer *sticker.Summarizer
	stealer    *sticker.Stealer
}

func initStickers(d RuntimeDependencies) (RuntimeContribution, error) {
	store, err := sticker.NewSQLStore(d.db, d.instanceID, filepath.Join(d.dir, "sticker"))
	if err != nil {
		return RuntimeContribution{}, err
	}
	vision := &sticker.LLMVisionCaller{Scope: d.scope, Provider: d.models.vision, ModelName: "model-router-vision"}
	summarizer := sticker.NewInactiveSummarizer(store, vision, d.scope)
	stealer := sticker.NewStealer(store, summarizer)
	d.scope.Log().InfoWithConsoleSummary(logs.SYSTEM, "✓ 表情包摘取子系统已初始化", "✓ 表情包摘取子系统已初始化")
	return RuntimeContribution{
		services: runtimeServices{stickers: &runtimeStickers{store: store, summarizer: summarizer, stealer: stealer}},
		tools:    []llm.ToolExecutor{tools.SendStickerTool(store, d.prefix), tools.StealStickerTool(stealer)},
	}, nil
}

func initSkills(d RuntimeDependencies) (RuntimeContribution, error) {
	module := &skills.Module{Store: skills.NewStore(d.db, d.instanceID)}
	c := RuntimeContribution{services: runtimeServices{skills: module}}
	for _, tool := range tools.NativeSkillTools(module, d.features.sandbox, d.memory.sessions) {
		c.tools = append(c.tools, tool)
	}
	handler := skillservice.New(module.Store, d.mcpGetenv)
	c.handle("/api/skills", handler)
	c.handle("/api/skills/", handler)
	return c, nil
}

func initAgentTools(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	engine := d.engine
	c.tools = append(c.tools, tools.NewChatHistoryTool(engine), tools.NewToolHistoryTool(engine),
		tools.OverrideFrostAgentConfigTool(engine, d.settingsWriteMu),
		tools.InspectMessageImageTool(engine), tools.SubAgentTool(engine))
	return c, nil
}
