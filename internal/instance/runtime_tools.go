package instance

import (
	"path/filepath"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox/codeinterpreter"
	skillservice "github.com/GuaiZai233/FrostAgent/internal/service/skills"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func newRuntimeSandbox(d *runtimeBuild) sandbox.BackendFactory {
	manager, logger := d.sandboxManager, d.logger
	return func(cfg sandbox.Config) sandbox.Backend {
		return codeinterpreter.New(cfg, codeinterpreter.WithLogger(logger),
			codeinterpreter.WithNetworkPolicy(func() bool { return manager.Get().AllowNetwork }))
	}
}

// Only the isolated client is replaceable. Host assembly always scopes the
// namespace, preserves the policy owner and shares the same DynamicBackend
// with the engine (including destination-bound imports and releases).
func initToolsWithSandbox(d *runtimeBuild, factory sandbox.BackendFactory) sandbox.Backend {
	config, sandboxManager, instanceID := d.config, d.sandboxManager, d.instanceID
	d.tools = append(d.tools,
		tools.SendMsgTool(), tools.QQTool(), tools.SendRichImageTool(config.Get),
		tools.StaySilentTool(), tools.TimeSleepTool(config.Get),
	)
	if d.securityController != nil {
		d.tools = append(d.tools, tools.NewBanUserTool(d.securityController))
	}

	var dynamicSandbox *sandbox.DynamicBackend
	if sandboxManager != nil {
		dynamicSandbox = sandbox.NewDynamicBackend(func() sandbox.Config {
			cfg := sandboxManager.Get()
			cfg.PolicyOwner = cfg.Owner()
			cfg.SessionNamespace = strings.TrimRight(cfg.SessionNamespace, "/") + "/" + instanceID
			return cfg
		}, factory)
		d.tools = append(d.tools, tools.ExecuteCommandTool(dynamicSandbox))
		// Sandbox file tools are subagent-only and never reach the main model.
		d.childTools = []llm.ToolExecutor{tools.SandboxReadFileTool(dynamicSandbox), tools.SandboxWriteFileTool(dynamicSandbox)}
	}
	// Always registered: the adapter reports a disabled or unhealthy sandbox
	// for each import instead of the model seeing an unknown tool.
	d.tools = append(d.tools, tools.ImportReceivedFileTool())
	return sandboxBackend(dynamicSandbox)
}

type runtimeStickers struct {
	store      *sticker.Store
	summarizer *sticker.Summarizer
	stealer    *sticker.Stealer
}

func newRuntimeStickers(d *runtimeBuild, provider core.LLMProvider) (*runtimeStickers, error) {
	store, err := sticker.NewSQLStore(d.db, d.instanceID, filepath.Join(d.dir, "sticker"))
	if err != nil {
		return nil, err
	}
	vision := &sticker.LLMVisionCaller{Scope: d.Scope, Provider: provider, ModelName: modelservice.Name}
	summarizer := sticker.NewInactiveSummarizer(store, vision, d.Scope)
	stealer := sticker.NewStealer(store, summarizer)
	d.Scope.Log().InfoWithConsoleSummary(logs.SYSTEM, "✓ 表情包摘取子系统已初始化", "✓ 表情包摘取子系统已初始化")
	d.tools = append(d.tools, tools.SendStickerTool(store, d.prefix), tools.StealStickerTool(stealer))
	return &runtimeStickers{store: store, summarizer: summarizer, stealer: stealer}, nil
}

func initSkills(d *runtimeBuild, backend sandbox.Backend, sessions *llm.SessionManager) *skills.Module {
	module := &skills.Module{Store: skills.NewStore(d.db, d.instanceID)}
	for _, tool := range tools.NativeSkillTools(module, backend, sessions) {
		d.tools = append(d.tools, tool)
	}
	handler := skillservice.New(module.Store, d.mcpGetenv)
	d.handle("/api/skills", handler)
	d.handle("/api/skills/", handler)
	return module
}

func initAgentTools(d *runtimeBuild, engine *llm.Engine) {
	d.tools = append(d.tools,
		tools.OverrideFrostAgentConfigTool(engine, d.settingsWriteMu),
		tools.InspectMessageImageTool(engine), tools.SubAgentTool(engine))
}
