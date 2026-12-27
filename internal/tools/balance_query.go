package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func balanceQueryBinding(engine *llm.Engine, load func() *pluginlife.Run) Tool {
	call := func(ctx context.Context, operation string) (any, error) {
		r := load()
		run, _ := llm.RunContextFromContext(ctx)
		if r == nil || (run.InstanceID != "" && run.InstanceID != engine.InstanceID) {
			return nil, toolruntime.ErrUnavailable
		}
		return r.ServiceByName(balanceService).CallOperation(ctx, operation, nil)
	}
	return Tool{
		name:        balancequery.ToolName,
		description: "查询管理员配置的 API 账户额度。请求端点、参数和 API key 由 FrostAgent 后端管理，不接受模型传入。返回查询接口的原始响应正文。",
		parameter:   map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		// The console checks prerequisites before switching a disabled tool back on.
		configuredForContext: func(ctx context.Context) bool {
			value, err := call(ctx, "configured")
			return err == nil && value == true
		},
		executeContext: func(ctx context.Context, args string) (string, error) {
			var input map[string]json.RawMessage
			if json.Unmarshal([]byte(args), &input) != nil || input == nil || len(input) != 0 {
				return "", errors.New("balance_query 不接受参数")
			}
			if !engine.ToolEnabled(balancequery.ToolName) {
				return "", toolruntime.ErrUnavailable
			}
			value, err := call(ctx, "query")
			if err != nil {
				return "", err
			}
			text, ok := value.(string)
			if !ok {
				return "", pluginlife.ErrOperation
			}
			return text, nil
		},
	}
}
