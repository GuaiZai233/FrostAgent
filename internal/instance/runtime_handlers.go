package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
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

func (d *runtimeBuild) hostManagement() {
	db := d.db
	settingsService := settings.NewScoped(d.config, d.global, d.sandboxManager)
	backend := string(db.Backend)
	logger := d.logger
	var sessionManager *llm.SessionManager
	var routerManager *modelrouter.Manager
	if d.Engine != nil {
		sessionManager, routerManager = d.Engine.SessionManager, d.Engine.ModelRouter
	}
	settingsService.SetEmbeddingStorage(backend, func(ctx context.Context) error {
		if routerManager == nil {
			return fmt.Errorf("embedding route is unavailable")
		}
		if _, err := routerManager.Snapshot().Resolve(modelrouter.WorkloadEmbedding, modelrouter.Scope{}); err != nil {
			return fmt.Errorf("请先配置可用的 Embedding 模型路由: %w", err)
		}
		_, err := db.EnsureEmbeddingStorage(ctx)
		return err
	}, func(ctx context.Context) error {
		if routerManager == nil {
			return fmt.Errorf("embedding route is unavailable")
		}
		if _, err := routerManager.Snapshot().Resolve(modelrouter.WorkloadEmbedding, modelrouter.Scope{}); err != nil {
			return fmt.Errorf("embedding route is unavailable: %w", err)
		}
		return db.CheckEmbeddingPrerequisites(ctx)
	})
	d.handle("/api/persistence", http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		var checkpointStatus sessionstate.Status
		if sessionManager != nil && sessionManager.Checkpoints != nil {
			checkpointStatus = sessionManager.Checkpoints.Status()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"logs": logger.PersistenceStatus(), "sessions": checkpointStatus})
	}))
	settingsPath, settingsHandler := pbconnect.NewSettingsServiceHandler(settingsService)
	d.handle(settingsPath, settingsHandler)

	logsPath, logsHandler := pbconnect.NewLogServiceHandler(logsvc.New(logger))
	d.handle(logsPath, logsHandler)
	d.handle(logs.LogImagePathPrefix, http.HandlerFunc(logger.ImageHandler))
}

func initManagement(d *runtimeBuild, actions *actionscat.Client, dispatcher *core.DefaultDispatcher) {
	engine, scope, logger, db, instanceID := d.Engine, d.Scope, d.logger, d.db, d.instanceID
	mcpGetenv := d.mcpGetenv
	stickerStore, summarizer := d.stickers.store, d.stickers.summarizer
	// ConnectRPC 服务注册
	botPath, botHandler := pbconnect.NewBotStatusServiceHandler(botstatus.New(engine, engine.Version, d.wsListenAddr))
	d.handle(botPath, botHandler)

	routerPath, routerHandler := pbconnect.NewModelRouterServiceHandler(routersvc.New(engine.ModelRouter))
	d.handle(routerPath, routerHandler)

	mcpPath, mcpHandler := pbconnect.NewMCPServiceHandler(mcpsvc.NewScoped(d.mcpManager, mcpGetenv))
	d.handle(mcpPath, mcpHandler)

	dialogueSvc := dialogue.NewSQL(db, instanceID, engine, dialogue.WithLogger(logger))
	dialogueServicePath, dialogueHandler := pbconnect.NewDialogueServiceHandler(
		dialogueSvc,
	)
	d.handle(dialogueServicePath, dialogueHandler)

	if stickerStore != nil {
		stickerSvc := stickersvc.New(stickerStore, summarizer)
		stickerPath, stickerHandler := pbconnect.NewStickerServiceHandler(stickerSvc)
		d.handle(stickerPath, stickerHandler)
		d.handle("/api/sticker/", http.HandlerFunc(stickerSvc.ImageHandler()))
	}

	msgSvc := messages.New(dispatcher, instanceID, scope.Getenv)
	d.handle("/api/v1/messages/send", msgSvc)

	actionsCatSvc := actionscatsvc.NewScoped(actions, instanceID, mcpGetenv)
	d.handle("/api/actionscat/", actionsCatSvc)
	d.handle("/api/actionscat", actionsCatSvc)
	d.handle("/api/v1/actionscat/", actionsCatSvc)
	d.handle("/api/v1/actionscat", actionsCatSvc)
}

func initPlatform(d *runtimeBuild, connection wsclient.Config, actions *actionscat.Client, dispatcher *core.DefaultDispatcher) *scheduledtasks.Service {
	engine, scope := d.Engine, d.Scope
	ob := onebot.NewAdapter(engine)
	d.onClose("platform", ob.CloseConnections)
	ob.ConfigureConnection(connection)
	ob.SetIncomingDispatcher(actions)
	ob.SetStealer(d.stickers.stealer)
	scheduled := newScheduledTasks(d.db, d.instanceID, engine, d.mcpManager, dispatcher, scope)
	scheduledHandler := scheduledTasksHandler(scheduled, scope, d.mcpGetenv, d.stopping)
	d.handle(scheduledtasks.Path, scheduledHandler)
	d.handle(scheduledtasks.Path+"/", scheduledHandler)
	// Keep reverse connections and browser mock sessions available. The adapter
	// rejects real inbound connections in forward mode.
	d.handle("/ws/onebot", http.HandlerFunc(ob.Handler()))
	d.tools = append(d.tools, tools.ScheduleTaskTool(scheduled, scope))
	d.Onebot = ob
	dispatcher.RegisterAdapter(ob)
	return scheduled
}

func (r *Runtime) resolveAwareness(target llm.AwarenessTarget) (llm.AwarenessSender, bool) {
	if r.Onebot == nil || (target.AdapterID != "" && target.AdapterID != "onebot") || !memory.IsQQPlatform(target.Platform) {
		return nil, false
	}
	return r.Onebot.SendAwareness, r.Onebot.AwarenessReady()
}
