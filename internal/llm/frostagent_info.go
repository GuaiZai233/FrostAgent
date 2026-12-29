package llm

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
)

// DialogueModelForRun returns the upstream and display names for the dialogue
// workload. It resolves against the request's own route snapshot and scope,
// so group-specific bindings are honored. Calls without a request context
// (for example, an out-of-band status query) use the global route.
func DialogueModelForRun(ctx context.Context, models *modelservice.Client) (upstreamModel, displayName string, err error) {
	if models == nil {
		return "", "", errors.New("model service unavailable")
	}
	var snapshot *modelservice.Snapshot
	var scope modelservice.Scope
	if run, ok := RunContextFromContext(ctx); ok {
		snapshot = run.RouteSnapshot
		scope = run.RouteScope
	}
	if snapshot == nil {
		snapshot = models.Snapshot(ctx)
	}
	target, err := snapshot.Resolve(ctx, modelservice.WorkloadDialogue, scope)
	if err != nil {
		return "", "", err
	}
	return target.UpstreamModel, target.DisplayNameOrUpstream(), nil
}
