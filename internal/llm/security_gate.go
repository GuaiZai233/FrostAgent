package llm

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

var ErrBanUserSuccess = security.ErrBanUserSuccess

// Classifiers follow the turn deadline and cancellation, without inheriting
// its tool authority, platform hooks or private model ticket.
type reviewLifetime struct{ context.Context }

func (reviewLifetime) Value(any) any { return nil }

func reviewContext(ctx context.Context) context.Context {
	return pluginlife.CarryCallPathMarkers(reviewLifetime{ctx}, ctx)
}

func (run RunContext) modelRetired() bool {
	return run.RouteSnapshot != nil && !run.RouteSnapshot.Available()
}

// Legacy tool-result and child reviews share the original model consumer.
// An Agent plugin has its own consumer, whose ticket the classifier cannot use.
func (e *Engine) classifierContext(ctx context.Context) context.Context {
	review := reviewContext(ctx)
	if e.agentRun == nil && e.Models != nil {
		if run, ok := RunContextFromContext(ctx); ok && run.RouteSnapshot != nil {
			return e.Models.WithSnapshot(review, run.RouteSnapshot)
		}
	}
	return review
}

func runActor(run RunContext) security.Principal {
	platform := run.ActorPlatform
	if platform == "" {
		platform = run.RouteScope.Platform
	}
	return security.Principal{Platform: platform, UserID: run.ActorUserID}
}

func runPrincipal(run RunContext) (security.Principal, error) {
	actor := runActor(run)
	return security.NewPrincipal(actor.Platform, actor.UserID)
}

// Standalone legacy engines may have no controller. Keep that behavior local
// to this adapter; an unconfigured agentservice.Gate never authorizes a turn.
func (e *Engine) securityGate(run RunContext) (agentservice.Gate, bool) {
	if e.Security == nil {
		return agentservice.Gate{}, false
	}
	instance := e.InstanceID
	if instance == "" {
		instance = run.InstanceID
	}
	return agentservice.NewGate(e.Security, e.Log(), runActor(run), instance, run.SessionID, run.Mock), true
}

func (e *Engine) securityAccessContext(ctx context.Context, run RunContext) error {
	gate, ok := e.securityGate(run)
	if !ok {
		return nil
	}
	return gate.CheckAccess(ctx)
}

func (e *Engine) securityEvaluate(run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) (bool, security.WatchdogDecision) {
	return e.securityEvaluateContext(e.Context(), run, stage, source, content, tool)
}

func (e *Engine) securityEvaluateContext(ctx context.Context, run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) (bool, security.WatchdogDecision) {
	gate, ok := e.securityGate(run)
	if !ok {
		return false, security.WatchdogDecision{}
	}
	decision := gate.Evaluate(e.classifierContext(ctx), stage, source, content, tool)
	return security.Blocks(decision.Action), decision
}

func (r *dialogueRun) reviewToolResult(ctx context.Context, name, content string) agentservice.ToolReview {
	gate, ok := r.engine.securityGate(r.runCtx)
	if !ok {
		return agentservice.ToolReview{}
	}
	review := gate.ReviewResult(r.engine.classifierContext(ctx), name, content)
	if r.hasRunCtx {
		mergeSecurityNotice(&r.runCtx, review.Warning)
	}
	return review
}

func (e *Engine) securityBlocks(run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) bool {
	blocked, _ := e.securityEvaluate(run, stage, source, content, tool)
	return blocked
}
