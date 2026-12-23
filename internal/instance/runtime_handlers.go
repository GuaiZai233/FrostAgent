package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	actionscatsvc "github.com/GuaiZai233/FrostAgent/internal/service/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/service/botstatus"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
	logsvc "github.com/GuaiZai233/FrostAgent/internal/service/logs"
	mcpsvc "github.com/GuaiZai233/FrostAgent/internal/service/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/service/messages"
	routersvc "github.com/GuaiZai233/FrostAgent/internal/service/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/service/settings"
	stickersvc "github.com/GuaiZai233/FrostAgent/internal/service/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func initManagement(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	engine, scope, logger, db, instanceID := d.engine, d.scope, d.logger, d.db, d.instanceID
	mcpGetenv := d.mcpGetenv
	sessionManager, routerManager := d.memory.sessions, d.models.router
	stickerStore, summarizer := d.stickers.store, d.stickers.summarizer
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

	actionsCatSvc := actionscatsvc.NewScoped(d.actions, instanceID, mcpGetenv)
	c.handle("/api/actionscat/", actionsCatSvc)
	c.handle("/api/actionscat", actionsCatSvc)
	c.handle("/api/v1/actionscat/", actionsCatSvc)
	c.handle("/api/v1/actionscat", actionsCatSvc)
	return c, nil
}

type runtimePlatform struct {
	adapter   *onebot.Adapter
	scheduled *scheduledtasks.Service
}

func initPlatform(d RuntimeDependencies) (RuntimeContribution, error) {
	var c RuntimeContribution
	engine, scope := d.engine, d.scope
	ob := onebot.NewAdapter(engine)
	c.onClose(ob.CloseConnections)
	ob.ConfigureConnection(d.connection)
	ob.SetIncomingDispatcher(d.actions)
	ob.SetStealer(d.stickers.stealer)
	scheduled := newScheduledTasks(d.db, d.instanceID, engine, d.mcpManager, d.dispatcher, scope)
	scheduledHandler := scheduledTasksHandler(scheduled, scope, d.mcpGetenv, d.stopping)
	c.handle(scheduledtasks.Path, scheduledHandler)
	c.handle(scheduledtasks.Path+"/", scheduledHandler)
	// Keep reverse connections and browser mock sessions available. The adapter
	// rejects real inbound connections in forward mode.
	c.handle("/ws/onebot", http.HandlerFunc(ob.Handler()))
	c.services.platform = &runtimePlatform{adapter: ob, scheduled: scheduled}
	c.tools = []llm.ToolExecutor{tools.ScheduleTaskTool(scheduled, scope)}
	return c, nil
}

func (p *runtimePlatform) resolveAwareness(target llm.AwarenessTarget) (llm.AwarenessSender, bool) {
	if (target.AdapterID != "" && target.AdapterID != "onebot") || !memory.IsQQPlatform(target.Platform) {
		return nil, false
	}
	return p.adapter.SendAwareness, p.adapter.AwarenessReady()
}
