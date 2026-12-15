package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
)

// NewMemoryTool retains the direct Engine constructor used outside P3.
func NewMemoryTool(engine *llm.Engine) Tool { return memoryTool(engine.LegacyMemory) }

// NativeMemoryTool binds a generation's module without depending on an Engine.
func NativeMemoryTool(module *memory.Module) Tool {
	return memoryTool(func() *memory.Module { return module })
}

func memoryTool(module func() *memory.Module) Tool {
	def := memory.ToolDefinition()
	return Tool{name: def.Name, description: def.Description, parameter: def.Parameters,
		executeResult: func(ctx context.Context, args string) (core.ToolExecutionResult, error) {
			run, _ := llm.RunContextFromContext(ctx)
			return module().ExecuteTool(ctx, run.MemoryTurn(), args)
		}}
}
