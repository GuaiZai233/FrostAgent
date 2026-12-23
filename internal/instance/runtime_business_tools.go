package instance

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

const (
	balanceServiceName         = "balance"
	balanceConfiguredOperation = "configured"
	balanceQueryOperation      = "query"
)

// The native provider owns credential resolution. Consumers get revocable
// calls, never the router, configuration store, API key or endpoint.
func initBalanceQuery(d RuntimeDependencies) (RuntimeContribution, error) {
	router, get := d.models.router, d.config.Get
	resolve := func(endpointID string) (balancequery.ProviderCredential, error) {
		credential, err := router.EndpointCredential(endpointID)
		return balancequery.ProviderCredential{APIKey: credential.APIKey, BaseURL: credential.BaseURL}, err
	}
	configured := func(context.Context, any) (any, error) { return balancequery.Configured(get, resolve), nil }
	query := func(ctx context.Context, _ any) (any, error) { return balancequery.Query(ctx, get, resolve) }
	provider := pluginlife.Definition{
		ID: "balance", Source: pluginlife.Native, Version: d.engine.Version,
		ProvidesServices: []string{balanceServiceName},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			// Keep the phase 1 private exports available for existing native
			// consumers while public consumers depend on the stable service name.
			if err := r.Provide("configured", configured); err != nil {
				return err
			}
			if err := r.Provide("query", query); err != nil {
				return err
			}
			return r.ProvideService(balanceServiceName, map[string]pluginlife.Handler{
				balanceConfiguredOperation: configured,
				balanceQueryOperation:      query,
			})
		},
	}
	type binding struct {
		run    *pluginlife.Run
		handle toolruntime.Handle
	}
	var current atomic.Pointer[binding]
	// The console projection is stable. Actual dispatch pins the generation
	// advertised to the model, even during replacement or a dependency outage.
	bind := func(load func() *binding) tools.Tool {
		return tools.BalanceQueryBindingContext(func(ctx context.Context) bool {
			b := load()
			if b == nil {
				return false
			}
			value, err := b.run.ServiceByName(balanceServiceName).CallOperation(ctx, balanceConfiguredOperation, nil)
			return err == nil && value == true
		}, func(ctx context.Context) (string, error) {
			b := load()
			if b == nil {
				return "", toolruntime.ErrUnavailable
			}
			value, err := b.run.ServiceByName(balanceServiceName).CallOperation(ctx, balanceQueryOperation, nil)
			if err != nil {
				return "", err
			}
			text, ok := value.(string)
			if !ok {
				return "", pluginlife.ErrOperation
			}
			return text, nil
		})
	}
	consumer := pluginlife.Definition{ID: "balance-query", Source: pluginlife.Native, Version: d.engine.Version, RequiresServices: []string{balanceServiceName}}
	consumer.Activate = func(_ context.Context, r *pluginlife.Run) error {
		next := &binding{run: r}
		group, err := d.engine.PrepareNativeTool(bind(func() *binding { return next }), "balance-query", r.Generation)
		if err != nil {
			return err
		}
		next.handle = group.Handle(balancequery.ToolName)
		r.Own(func() error { current.CompareAndSwap(next, nil); next.handle.Dispose(); return nil })
		return r.Stage(func(ctx context.Context, old *pluginlife.Run) error {
			var previous []toolruntime.Handle
			if old != nil {
				before := current.Load()
				if before == nil || before.run != old {
					return pluginlife.ErrConflict
				}
				previous = []toolruntime.Handle{before.handle}
			}
			return group.Publish(ctx, previous, func() { current.Store(next) })
		}, nil)
	}
	return RuntimeContribution{plugins: []pluginlife.Definition{provider, consumer}, catalog: []llm.ToolExecutor{bind(current.Load)}}, nil
}

func initActionsCat(d RuntimeDependencies) (RuntimeContribution, error) {
	// Management and inbound dispatch borrow the same client as the router.
	client := actionscat.New(d.scope.Getenv)
	return RuntimeContribution{
		services: runtimeServices{actions: client},
		tools:    []llm.ToolExecutor{tools.ActionsCatTool(client, d.scope)},
	}, nil
}

func initHistoryTools(d RuntimeDependencies) (RuntimeContribution, error) {
	chat, calls := tools.NativeHistoryTools(d.engine.ChatHistory, d.engine.ToolHistory)
	return RuntimeContribution{tools: []llm.ToolExecutor{chat, calls}}, nil
}

func initRuntimeInfo(d RuntimeDependencies) (RuntimeContribution, error) {
	engine, mcpManager, sandboxManager := d.engine, d.mcpManager, d.sandboxManager
	actionsCatClient, ob := d.actions, d.platform.adapter
	features, stickers := d.features, d.stickers
	// Read-only self-description. Registered after the adapters so it can report
	// live platform connections; every value is read at call time.
	source := tools.FrostAgentInfoSource{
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
			sandboxEnabled := features.sandbox != nil && sandboxManager != nil && sandboxManager.Get().Enabled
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
				tools.FeatureSticker:         stickers.store != nil,
			}
		},
	}
	return RuntimeContribution{tools: []llm.ToolExecutor{tools.FrostAgentInfoTool(source)}}, nil
}
