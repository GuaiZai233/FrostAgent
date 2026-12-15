package tools

import (
	"context"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
)

type Tool struct {
	name              string
	description       string
	parameter         any //用于大模型生成json schema
	execute           func(args string) (string, error)
	executeContext    func(ctx context.Context, args string) (string, error)
	executeResult     func(ctx context.Context, args string) (core.ToolExecutionResult, error)
	enabled           func() bool
	disabledError     error
	unavailableReason func(context.Context) error
	// configured and configuredForContext gate model discovery; stale calls
	// retain executor-specific feedback.
	configured           func() bool
	configuredForContext func(context.Context) bool
	// legacySettings lists retired names whose persisted disables can be cleared.
	legacySettings map[string]string
	// proactiveAllowed marks tools permitted during an unaddressed proactive
	// turn. send_message additionally requires the engine's narrow reply gate.
	proactiveAllowed bool
}

// IsEnabled reports whether this tool is currently available to the model.
func (t Tool) IsEnabled() bool {
	return t.IsEnabledForContext(context.Background())
}

// IsEnabledForContext reports availability for a particular agent turn.
func (t Tool) IsEnabledForContext(ctx context.Context) bool {
	return (t.enabled == nil || t.enabled()) && (t.configured == nil || t.configured()) &&
		(t.configuredForContext == nil || t.configuredForContext(ctx))
}

// UnavailableReason retains a tool-specific diagnosis without running a
// hidden or disabled executor. A nil reason uses the generic rejection.
func (t Tool) UnavailableReason(ctx context.Context) error {
	if t.enabled != nil && !t.enabled() {
		return t.disabledError
	}
	if t.unavailableReason != nil {
		return t.unavailableReason(ctx)
	}
	return nil
}

// IsProactiveAllowed reports whether the tool is safe to call during an
// unaddressed proactive turn. It defaults to false.
func (t Tool) IsProactiveAllowed() bool {
	return t.proactiveAllowed
}

func (t Tool) Name() string {
	return t.name // 返回字段里的值
}

func (t Tool) Description() string {
	return t.description
}

// LegacyToolSettings exposes recovery metadata without registering executors.
func (t Tool) LegacyToolSettings() map[string]string {
	return t.legacySettings
}

func (t Tool) Parameters() map[string]any {
	if params, ok := t.parameter.(map[string]any); ok {
		return params
	}
	return nil
}

func (t Tool) Execute(args string) (string, error) {
	return t.ExecuteContext(context.Background(), args)
}

// ExecuteContext supplies request-local values to tools that need them.
func (t Tool) ExecuteContext(ctx context.Context, args string) (string, error) {
	if t.enabled != nil && !t.enabled() {
		return "", t.disabledError
	}
	if t.executeResult != nil {
		result, err := t.executeResult(ctx, args)
		return result.Content, err
	}
	if t.executeContext != nil {
		return t.executeContext(ctx, args)
	}
	if t.execute == nil {
		return "", fmt.Errorf("tool %s has no executor", t.name)
	}
	return t.execute(args)
}

// ExecuteResult returns execution metadata without changing the legacy API.
func (t Tool) ExecuteResult(ctx context.Context, args string) (core.ToolExecutionResult, error) {
	if t.enabled != nil && !t.enabled() {
		return core.ToolExecutionResult{}, t.disabledError
	}
	if t.executeResult != nil {
		return t.executeResult(ctx, args)
	}
	content, err := t.ExecuteContext(ctx, args)
	return textResult(content), err
}

func textResult(content string) core.ToolExecutionResult {
	return core.ToolExecutionResult{Content: content}
}
