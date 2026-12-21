package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
)

func BalanceQueryTool(get func(string) string, resolve balancequery.KeyResolver) Tool {
	return BalanceQueryBinding(func() bool { return balancequery.Configured(get, resolve) }, func(ctx context.Context) (string, error) { return balancequery.Query(ctx, get, resolve) })
}

// BalanceQueryBinding keeps credentials and configuration on the provider
// side. Only the result and the configured flag are exposed to the tool.
func BalanceQueryBinding(configured func() bool, query func(context.Context) (string, error)) Tool {
	return BalanceQueryBindingContext(func(context.Context) bool {
		if configured == nil {
			return true
		}
		return configured()
	}, query)
}

// BalanceQueryBindingContext preserves the management IsEnabled() probe while
// allowing a provider-side configured check to observe request cancellation
// and deadlines during catalog discovery.
func BalanceQueryBindingContext(configured func(context.Context) bool, query func(context.Context) (string, error)) Tool {
	return Tool{
		name:                 balancequery.ToolName,
		description:          "查询管理员配置的 API 账户额度。请求端点、参数和 API key 由 FrostAgent 后端管理，不接受模型传入。返回查询接口的原始响应正文。",
		parameter:            map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		configuredForContext: configured,
		executeContext:       func(ctx context.Context, args string) (string, error) {
			var input map[string]json.RawMessage
			if json.Unmarshal([]byte(args), &input) != nil || input == nil || len(input) != 0 {
				return "", errors.New("balance_query 不接受参数")
			}
			return query(ctx)
		},
	}
}
