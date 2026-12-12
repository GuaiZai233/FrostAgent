package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// reportToolFailure records a known failure, never inferring errors from tool
// output. Successful output and task stdout/stderr retain their own contracts.
func reportToolFailure(ctx context.Context, summary string, err error) string {
	run, _ := llm.RunContextFromContext(ctx)
	return runtimescope.FromContext(ctx).Log().ReportToolError(logs.TOOL, summary, err, run.SessionID)
}

func reportToolJSONError(ctx context.Context, err error) string {
	return reportToolFailure(ctx, "参数解析错误", invalidToolArguments("请按工具参数定义提供有效的 JSON 对象", err))
}

func invalidToolArguments(detail string, cause error) error {
	return core.NewToolFailure(core.ToolInvalidArguments, detail, cause)
}
