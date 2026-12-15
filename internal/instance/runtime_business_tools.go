package instance

import (
	"context"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

// Contribute at the original positions in the model catalog. Only the host
// holds the router, archive stores and live adapter for this generation.
func initBalanceQuery(d RuntimeDependencies) (RuntimeContribution, error) {
	router := d.models.router
	query := tools.BalanceQueryTool(d.config.Get, func(endpointID string) (balancequery.ProviderCredential, error) {
		credential, err := router.EndpointCredential(endpointID)
		return balancequery.ProviderCredential{APIKey: credential.APIKey, BaseURL: credential.BaseURL}, err
	})
	return RuntimeContribution{tools: []llm.ToolExecutor{query}}, nil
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
