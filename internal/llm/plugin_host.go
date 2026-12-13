//go:build plugins

package llm

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// PluginHost exposes the installed P1 registry to the Go instance assembly,
// not to JS. Only live foreground runs may enter this experimental boundary.
func (e *Engine) PluginHost() (*toolruntime.Registry, func(context.Context) (RunContext, bool)) {
	return e.toolRegistry, func(ctx context.Context) (RunContext, bool) {
		run, ok := RunContextFromContext(ctx)
		child, _ := ctx.Value(subagentCatalogKey{}).(bool)
		return run, ok && !child && !run.Mock && !run.Proactive && run.TempChat == nil && run.InstanceID == e.InstanceID && e.validToolRun(ctx, run)
	}
}
