package instance

import (
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

// Temporary construction for features that have not yet moved to pluginlife.
// Keep their references local. New plugins belong in the definition registry.
func configureLegacy(b *runtimeBuild) error {
	connection, err := wsclient.Load(b.config.Get, "ONEBOT")
	if b.enabled && err != nil {
		return fmt.Errorf("OneBot connection: %w", err)
	}
	models, err := newRuntimeModels(b)
	if err != nil {
		return fmt.Errorf("models: %w", err)
	}
	return configureLegacyAgent(b, connection, models, newRuntimeSandbox(b))
}

func configureLegacyAgent(b *runtimeBuild, connection wsclient.Config, models *runtimeModels, factory sandbox.BackendFactory) error {
	r, scope := b.Runtime, b.Scope
	mem, err := newRuntimeMemory(b, models.router)
	if err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	backend := initToolsWithSandbox(b, factory)
	actions := actionscat.New(scope.Getenv)
	b.tools = append(b.tools, tools.ActionsCatTool(actions, scope))
	stickers, err := newRuntimeStickers(b, models.vision)
	if err != nil {
		return fmt.Errorf("stickers: %w", err)
	}
	r.stickers, r.classifier = stickers, models.classifier
	skills := initSkills(b, backend, mem.sessions)
	dispatcher := core.NewDefaultDispatcher()
	engine := newRuntimeAgent(b, models, mem, skills, backend, dispatcher)
	r.Engine = engine
	initHistoryTools(b)
	initAgentTools(b, engine)
	initManagement(b, actions, dispatcher)
	scheduled := initPlatform(b, connection, actions, dispatcher)
	initRuntimeInfo(b, actions, backend)
	initStorageUsage(b, engine)
	engine.Awareness = &llm.AwarenessService{
		Engine: engine, Module: proactive.NewAwarenessModule(scope.Getenv), Resolve: r.resolveAwareness,
	}
	// None of these workers may run on a disabled or unpublished candidate.
	r.startLegacy = func() {
		scope.Go(engine.SessionManager.RunCleanup)
		stickers.summarizer.Start()
		stickers.summarizer.EnqueueUnsummarized()
		if checkpoints := engine.SessionManager.Checkpoints; checkpoints != nil {
			scope.Go(func() { checkpoints.Run(scope.Context()) })
		}
		if history := engine.ChatHistory; history != nil {
			scope.Go(func() { history.Run(scope.Context()) })
		}
		if engine.MemoryEmbeddings != nil && scope.Context().Err() == nil {
			engine.MemoryEmbeddings.Start()
		}
		scope.Go(func() { engine.Awareness.Run(scope.Context()) })
		scope.Go(func() { scheduled.Run(scope.Context()) })
		if !connection.Disabled && connection.Mode == wsclient.Forward {
			scope.Go(func() { r.Onebot.RunClient(scope.Context()) })
		}
	}
	return nil
}
