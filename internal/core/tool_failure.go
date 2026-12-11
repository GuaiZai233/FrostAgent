package core

import (
	"context"
	"errors"
)

type ToolFailureKind string

const (
	ToolInvalidArguments ToolFailureKind = "参数无效"
	ToolUnavailable      ToolFailureKind = "工具不可用"
	ToolTimeout          ToolFailureKind = "执行超时"
	ToolRejected         ToolFailureKind = "操作被拒绝"
	ToolUnknownOutcome   ToolFailureKind = "执行结果未确认"
)

// toolFailure separates a tool-authored repair hint from the private cause.
// Detail must use trusted text such as field names and supported values.
// Keep input values, backend responses, and wrapped errors in cause.
type toolFailure struct {
	kind   ToolFailureKind
	detail string
	cause  error
}

func NewToolFailure(kind ToolFailureKind, detail string, cause error) error {
	return &toolFailure{kind: kind, detail: detail, cause: cause}
}

func (f *toolFailure) Error() string {
	if f.cause != nil {
		return f.cause.Error()
	}
	if f.detail != "" {
		return f.detail
	}
	return string(f.kind)
}

func (f *toolFailure) Unwrap() error { return f.cause }

// ToolFailureSummary formats a model-facing diagnosis without inspecting raw
// error text. Unknown failures may have partially completed an external action.
func ToolFailureSummary(summary string, err error) string {
	kind := ToolUnknownOutcome
	detail := ""
	var failure *toolFailure
	switch {
	case errors.As(err, &failure):
		kind, detail = failure.kind, failure.detail
	case errors.Is(err, context.DeadlineExceeded):
		kind = ToolTimeout
	}
	if detail == "" {
		switch kind {
		case ToolInvalidArguments:
			detail = "按工具参数定义修正后再试"
		case ToolUnavailable:
			detail = "使用当前可用的工具，或等待依赖恢复"
		case ToolRejected:
			detail = "请核对参数和目标平台的权限，避免原样重试"
		default:
			detail = "先确认操作是否已生效，再决定是否重试"
		}
	}
	return summary + "（" + string(kind) + "：" + detail + "）"
}
