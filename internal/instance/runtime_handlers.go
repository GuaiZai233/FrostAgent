package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	actionscatsvc "github.com/GuaiZai233/FrostAgent/internal/service/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/service/botstatus"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
	logsvc "github.com/GuaiZai233/FrostAgent/internal/service/logs"
	mcpsvc "github.com/GuaiZai233/FrostAgent/internal/service/mcp"
	memsvc "github.com/GuaiZai233/FrostAgent/internal/service/memory"
	"github.com/GuaiZai233/FrostAgent/internal/service/messages"
	routersvc "github.com/GuaiZai233/FrostAgent/internal/service/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/service/settings"
	skillservice "github.com/GuaiZai233/FrostAgent/internal/service/skills"
	stickersvc "github.com/GuaiZai233/FrostAgent/internal/service/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func initManagement(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	engine, scope, logger, db, instanceID := d.engine, d.scope, d.logger, d.db, d.instanceID
	skillStore, mcpGetenv := d.features.skills, d.mcpGetenv
	sessionManager, routerManager := d.memory.sessions, d.models.router
	stickerStore, summarizer := d.stickers.store, d.stickers.summarizer
	if skillStore != nil {
		c.handle("/api/skills", skillservice.New(skillStore, mcpGetenv))
		c.handle("/api/skills/", skillservice.New(skillStore, mcpGetenv))
	}
	// ConnectRPC 服务注册
	botPath, botHandler := pbconnect.NewBotStatusServiceHandler(botstatus.New(engine, engine.Version, d.wsListenAddr))
	c.handle(botPath, botHandler)

	settingsService := settings.NewScoped(d.config, d.global, d.sandboxManager)
	backend := string(db.Backend)
	settingsService.SetEmbeddingStorage(backend, func(ctx context.Context) error {
		if _, err := routerManager.Snapshot().Resolve(modelrouter.WorkloadEmbedding, modelrouter.Scope{}); err != nil {
			return fmt.Errorf("请先配置可用的 Embedding 模型路由: %w", err)
		}
		_, err := db.EnsureEmbeddingStorage(ctx)
		return err
	}, func(ctx context.Context) error {
		if _, err := routerManager.Snapshot().Resolve(modelrouter.WorkloadEmbedding, modelrouter.Scope{}); err != nil {
			return fmt.Errorf("embedding route is unavailable: %w", err)
		}
		return db.CheckEmbeddingPrerequisites(ctx)
	})
	c.handle("/api/persistence", http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		var checkpointStatus sessionstate.Status
		if sessionManager.Checkpoints != nil {
			checkpointStatus = sessionManager.Checkpoints.Status()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"logs": logger.PersistenceStatus(), "sessions": checkpointStatus})
	}))
	settingsPath, settingsHandler := pbconnect.NewSettingsServiceHandler(settingsService)
	c.handle(settingsPath, settingsHandler)

	routerPath, routerHandler := pbconnect.NewModelRouterServiceHandler(routersvc.New(engine.ModelRouter))
	c.handle(routerPath, routerHandler)

	logsPath, logsHandler := pbconnect.NewLogServiceHandler(logsvc.New(logger))
	c.handle(logsPath, logsHandler)
	c.handle(logs.LogImagePathPrefix, http.HandlerFunc(logger.ImageHandler))

	mcpPath, mcpHandler := pbconnect.NewMCPServiceHandler(mcpsvc.NewScoped(d.mcpManager, mcpGetenv))
	c.handle(mcpPath, mcpHandler)

	memoryService := memsvc.New(d.memory.store, d.memory.groups, engine.MemoryReflections)
	memoryService.SetEmbeddings(engine.MemoryEmbeddings)
	memoryPath, memoryHandler := pbconnect.NewMemoryServiceHandler(memoryService)
	c.handle(memoryPath, memoryHandler)

	dialogueSvc := dialogue.NewSQL(db, instanceID, engine, dialogue.WithLogger(logger))
	dialogueServicePath, dialogueHandler := pbconnect.NewDialogueServiceHandler(
		dialogueSvc,
	)
	c.handle(dialogueServicePath, dialogueHandler)

	if stickerStore != nil {
		stickerSvc := stickersvc.New(stickerStore, summarizer)
		stickerPath, stickerHandler := pbconnect.NewStickerServiceHandler(stickerSvc)
		c.handle(stickerPath, stickerHandler)
		c.handle("/api/sticker/", http.HandlerFunc(stickerSvc.ImageHandler()))
	}

	msgSvc := messages.New(d.dispatcher, instanceID, scope.Getenv)
	c.handle("/api/v1/messages/send", msgSvc)

	actionsCatSvc := actionscatsvc.NewScoped(d.features.actions, instanceID, mcpGetenv)
	c.handle("/api/actionscat/", actionsCatSvc)
	c.handle("/api/actionscat", actionsCatSvc)
	c.handle("/api/v1/actionscat/", actionsCatSvc)
	c.handle("/api/v1/actionscat", actionsCatSvc)
	return c, nil
}

type runtimePlatform struct {
	adapter   *onebot.Adapter
	scheduled *scheduledtasks.Service
	awareness *llm.AwarenessService
}

func initPlatform(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	engine, scope := d.engine, d.scope
	ob := onebot.NewAdapter(engine)
	c.onClose(ob.CloseConnections)
	ob.ConfigureConnection(d.connection)
	ob.SetIncomingDispatcher(d.features.actions)
	ob.SetStealer(d.stickers.stealer)
	scheduled := newScheduledTasks(d.db, d.instanceID, engine, d.mcpManager, d.dispatcher, scope)
	scheduledHandler := scheduledTasksHandler(scheduled, scope, d.mcpGetenv)
	c.handle(scheduledtasks.Path, scheduledHandler)
	c.handle(scheduledtasks.Path+"/", scheduledHandler)
	// Keep reverse connections and browser mock sessions available. The adapter
	// rejects real inbound connections in forward mode.
	c.handle("/ws/onebot", http.HandlerFunc(ob.Handler()))
	awareness := &llm.AwarenessService{Engine: engine, Resolve: func(target llm.AwarenessTarget) (llm.AwarenessSender, bool) {
		if (target.AdapterID != "" && target.AdapterID != "onebot") || !memory.IsQQPlatform(target.Platform) {
			return nil, false
		}
		return ob.SendAwareness, ob.AwarenessReady()
	}}
	c.services.platform = &runtimePlatform{adapter: ob, scheduled: scheduled, awareness: awareness}
	c.tools = []llm.ToolExecutor{tools.ScheduleTaskTool(scheduled, scope), runtimeInfoTool(d, ob)}
	return c, nil
}

func runtimeInfoTool(d RuntimeDependencies, ob *onebot.Adapter) llm.ToolExecutor {
	engine, mcpManager, sandboxManager := d.engine, d.mcpManager, d.sandboxManager
	actionsCatClient := d.features.actions
	// Read-only self-description. Registered after the adapters so it can report
	// live platform connections; every value is read at call time.
	return tools.FrostAgentInfoTool(tools.FrostAgentInfoSource{
		BotName: func() string { return engine.Getenv("BOT_NAME") },
		Aliases: func() []string { return strings.Split(engine.Getenv("BOT_ALIASES"), ",") },
		Version: func() string { return engine.Version },
		// /tempchat -np ignores the persona, so it must not learn the bot's name
		// from this tool either.
		HideIdentity: func(ctx context.Context) bool {
			runContext, ok := llm.RunContextFromContext(ctx)
			return ok && runContext.TempChat != nil && runContext.TempChat.NoPersonality
		},
		StartedAt: func() time.Time {
			return engine.StartedAt
		},
		Platforms: func() []string {
			var platforms []string
			if ob.ConnectionCount() > 0 {
				platforms = append(platforms, "onebot")
			}
			return platforms
		},
		DialogueModel: func(ctx context.Context) (upstreamModel, displayName string, err error) {
			return llm.DialogueModelForRun(ctx, engine.ModelRouter)
		},
		Features: func() map[string]bool {
			sandboxEnabled := d.features.sandbox != nil && sandboxManager != nil && sandboxManager.Get().Enabled
			mcpConnected := false
			if mcpManager != nil {
				for _, server := range mcpManager.ListServers() {
					if server.Status() == mcp.StatusConnected {
						mcpConnected = true
						break
					}
				}
			}
			return map[string]bool{
				tools.FeatureMemory:          engine.MemoryReader != nil,
				tools.FeatureVectorRetrieval: engine.MemoryEmbeddings != nil,
				tools.FeatureSandbox:         sandboxEnabled,
				tools.FeatureMCP:             mcpConnected,
				tools.FeatureActionsCat:      actionsCatClient.IsEnabled() && actionsCatClient.IsConfigured(),
				tools.FeatureSticker:         d.stickers.store != nil,
			}
		},
	})
}
