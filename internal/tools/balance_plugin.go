package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

const balanceService = "balance"

// BalancePlugins keeps credential resolution on the provider. The tool only
// receives revocable operations and depends on the public service name.
func BalancePlugins(version string, get func(string) string, engine *llm.Engine) (pluginlife.Definition, pluginlife.Definition, llm.ToolExecutor) {
	provider := pluginlife.Definition{ID: "balance", Source: pluginlife.Native, Version: version, ProvidesServices: []string{balanceService}}
	consumer := pluginlife.Definition{ID: "balance-query", Source: pluginlife.Native, Version: version, RequiresServices: []string{balanceService}}
	if engine == nil {
		return provider, consumer, nil
	}
	provider.OptionalServices = []string{balancequery.ReferenceService}
	provider.Activate = func(_ context.Context, r *pluginlife.Run) error {
		configured := func(ctx context.Context, _ any) (any, error) {
			_, err := balancequery.ConfiguredRequest(ctx, r, get, false)
			return err == nil, nil
		}
		query := func(ctx context.Context, _ any) (any, error) {
			return balancequery.ConfiguredRequest(ctx, r, get, true)
		}
		// Retain phase 1 private exports for existing native consumers.
		if err := r.Provide("configured", configured); err != nil {
			return err
		}
		if err := r.Provide("query", query); err != nil {
			return err
		}
		return r.ProvideService(balanceService, map[string]pluginlife.Handler{"configured": configured, "query": query})
	}
	var published nativeTools
	consumer.Activate = func(_ context.Context, r *pluginlife.Run) error {
		return published.stage(engine, r, balanceQueryBinding(engine, func() *pluginlife.Run { return r }))
	}
	return provider, consumer, balanceQueryBinding(engine, published.run)
}
