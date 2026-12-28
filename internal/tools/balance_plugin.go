package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// BalancePlugins keeps credential resolution on the provider. The tool only
// receives revocable operations and depends on the public service name.
func BalancePlugins(version string, get func(string) string, engine *llm.Engine) (pluginlife.Definition, pluginlife.Definition, llm.ToolExecutor) {
	const service = "balance"
	provider := pluginlife.Definition{ID: "balance", Source: pluginlife.Native, Version: version, ProvidesServices: []string{service}}
	consumer := pluginlife.Definition{ID: "balance-query", Source: pluginlife.Native, Version: version, RequiresServices: []string{service}}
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
		return r.ProvideService(service, map[string]pluginlife.Handler{"configured": configured, "query": query})
	}
	var published nativeTools
	bind := func(load func() *pluginlife.Run) Tool {
		return BalanceQueryBindingContext(func(ctx context.Context) bool {
			r := load()
			if r == nil {
				return false
			}
			value, err := r.ServiceByName(service).CallOperation(ctx, "configured", nil)
			return err == nil && value == true
		}, func(ctx context.Context) (string, error) {
			r := load()
			if r == nil {
				return "", toolruntime.ErrUnavailable
			}
			value, err := r.ServiceByName(service).CallOperation(ctx, "query", nil)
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
	consumer.Activate = func(_ context.Context, r *pluginlife.Run) error {
		return published.stage(engine, r, bind(func() *pluginlife.Run { return r }))
	}
	return provider, consumer, bind(published.run)
}
