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
	router := engine.ModelRouter
	resolve := func(endpointID string) (balancequery.ProviderCredential, error) {
		credential, err := router.EndpointCredential(endpointID)
		return balancequery.ProviderCredential{APIKey: credential.APIKey, BaseURL: credential.BaseURL}, err
	}
	configured := func(context.Context, any) (any, error) { return balancequery.Configured(get, resolve), nil }
	query := func(ctx context.Context, _ any) (any, error) { return balancequery.Query(ctx, get, resolve) }
	provider.Activate = func(_ context.Context, r *pluginlife.Run) error {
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
