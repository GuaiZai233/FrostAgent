package instance

import (
	"context"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func initRuntimeInfo(d *runtimeBuild, actionsCatClient *actionscat.Client, backend sandbox.Backend) {
	engine, mcpManager, sandboxManager := d.Engine, d.mcpManager, d.sandboxManager
	ob, stickers := d.Onebot, d.stickers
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
			sandboxEnabled := backend != nil && sandboxManager != nil && sandboxManager.Get().Enabled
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
	d.tools = append(d.tools, tools.FrostAgentInfoTool(source))
}
