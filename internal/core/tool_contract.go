package core

import "context"

// ToolBinding pairs a model-facing definition with its host-side executor.
// Only Definition crosses the model boundary. Registration, ownership and
// visibility belong to the runtime, not to the tool or its JSON schema.
type ToolBinding struct {
	Definition Tool
	Execute    ToolExecutor
}

// ToolExecutor handles one invocation. ToolCall is untrusted model input,
// including its ID; identity, scope and cancellation come from the host context.
// Keep the original argument string for tool-specific parsing and auditing.
// The caller must retain the result even on error (e.g. restricted originals).
type ToolExecutor func(context.Context, ToolCall) (ToolExecutionResult, error)
