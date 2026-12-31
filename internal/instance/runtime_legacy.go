package instance

import (
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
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
	b.managedPlugins = true
	initRuntimeModels(b)
	initRuntimeNativeTools(b)
	return configureLegacyAgent(b, connection, newRuntimeSandbox(b))
}

func configureLegacyAgent(b *runtimeBuild, connection wsclient.Config, factory sandbox.BackendFactory) error {
	r, scope, models := b.Runtime, b.Scope, b.models
	mem, err := newRuntimeMemory(b, models.client)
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
	r.stickers = stickers
	skills := initSkills(b, backend, mem.sessions)
	dispatcher := core.NewDefaultDispatcher()
	engine := newRuntimeAgent(b, mem, skills, backend, dispatcher)
	r.Engine = engine
	initAgentTools(b, engine)
	initManagement(b, actions, dispatcher)
	ob := onebot.NewAdapter(engine)
	ob.SetIncomingDispatcher(actions)
	ob.SetStealer(stickers.stealer)
	// The default distribution binds its existing engine at assembly. Service
	// errors never cause the scheduler to switch implementations.
	scheduled := initPlatform(b, connection, ob, dispatcher, engine.RunScheduledAgent)
	b.tools = append(b.tools, tools.ScheduleTaskTool(scheduled, scope))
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
		if engine.MemoryEmbeddings != nil && scope.Context().Err() == nil {
			engine.MemoryEmbeddings.Start()
		}
		scope.Go(func() { engine.Awareness.Run(scope.Context()) })
	}
	return nil
}
