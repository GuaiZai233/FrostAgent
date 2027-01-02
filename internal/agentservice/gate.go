// Package agentservice holds the agent business boundary shared by trusted Go
// adapters. It does not depend on the official engine or its run context.
package agentservice

import (
	"context"
	"errors"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// Gate pins trusted request metadata, not an access decision. It is never a
// guest capability: identity, dry-run mode and review stages come from Go.
type Gate struct {
	controller *security.Controller
	logger     *logs.Store
	actor      security.Principal
	actorErr   error
	instance   string
	session    string
	mock       bool
}

func NewGate(controller *security.Controller, logger *logs.Store, actor security.Principal, instance, session string, mock bool) Gate {
	p, err := security.NewPrincipal(actor.Platform, actor.UserID)
	return Gate{controller: controller, logger: logger, actor: p, actorErr: err, instance: instance, session: session, mock: mock}
}

func (g Gate) log() *logs.Store {
	if g.logger == nil {
		return logs.General
	}
	return g.logger
}

// CheckAccess also bounds legacy file reads that cannot be interrupted. The
// SQL lookup and access-store semaphore observe the caller's cancellation.
func (g Gate) CheckAccess(ctx context.Context) error {
	if g.controller == nil {
		return errors.New("security controller unavailable")
	}
	if g.actorErr != nil {
		return g.actorErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("access check panic: %v", r)
			}
		}()
		done <- g.controller.CheckAccessContext(ctx, g.actor)
	}()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g Gate) accessDenied(stage security.WatchdogStage, err error) security.WatchdogDecision {
	evalID := security.GenerateEvaluationID(stage)
	if errors.Is(err, security.ErrLocked) {
		return security.WatchdogDecision{Action: security.WatchdogBlock, Reason: "access denied / locked", EvaluationID: evalID}
	}
	kind, summary := security.ErrorType(err), security.SafeErrorSummary(err)
	principal := ""
	if g.actorErr == nil && g.actor.UserID != "" {
		principal = "principal=" + g.actor.Key() + " "
	}
	g.log().Error(logs.SYSTEM, fmt.Sprintf("安全控制存储状态异常 (Fail-Closed): %serror_type=%s reason=%s eval_id=%s", principal, kind, summary, evalID))
	return security.WatchdogDecision{
		Action: security.WatchdogBlock, Reason: "access control unavailable: " + summary,
		IsFailure: true, EvaluationID: evalID, ErrorType: kind, SafeSummary: summary,
	}
}

// RejectResponse audits the already observed access error. Retrying a failed
// lookup could incorrectly authorize a draft after the store recovers. A nil
// response means the failure occurred while refreshing the final receipt.
func (g Gate) RejectResponse(response *RejectedResponse, cause error) string {
	if response != nil && response.hasTool {
		return g.rejectedArguments(response.tool, g.accessDenied(security.StageToolArgument, cause)).Replacement
	}
	text, _ := g.reviewedReply("", g.accessDenied(security.StageModelOutput, cause))
	return text
}

// Evaluate returns the private security decision for callers with their own
// result policy (e.g. scheduled jobs reject filtered output). Never send the
// decision, classifier diagnostics or audit metadata to an agent provider.
func (g Gate) Evaluate(ctx context.Context, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) security.WatchdogDecision {
	if err := g.CheckAccess(ctx); err != nil {
		return g.accessDenied(stage, err)
	}
	// The existing ban_user exemption applies only to tool checkpoints, never
	// to ingress or replies. It does not bypass the principal lock above.
	toolStage := stage == security.StageToolArgument || stage == security.StageToolResult
	if g.controller.Mode() != security.ControlModeAggressive || toolStage && tool == security.BanUserToolName {
		return security.WatchdogDecision{Action: security.WatchdogPass}
	}
	wd := g.controller.Watchdog
	if wd == nil {
		evalID := security.GenerateEvaluationID(stage)
		g.log().Error(logs.SYSTEM, fmt.Sprintf("安全控制网关未配置 (Fail-Closed): error_type=unconfigured reason=watchdog is nil eval_id=%s", evalID))
		return security.WatchdogDecision{
			Action: security.WatchdogBlock, Reason: "watchdog unconfigured", IsFailure: true,
			EvaluationID: evalID, ErrorType: "unconfigured", SafeSummary: "watchdog is nil",
		}
	}
	meta := security.AuditEvent{Instance: g.instance, Session: g.session, Tool: tool}
	evaluate := wd.EvaluateWithContext
	if g.mock {
		evaluate = wd.EvaluateDryRunWithContext
	}
	d := evaluate(ctx, g.actor, stage, source, content, meta)
	// A classifier may finish successfully after its caller has gone away.
	// Never use that late verdict to release a tool call or reply.
	if err := ctx.Err(); err != nil && !security.Blocks(d.Action) {
		return security.WatchdogDecision{
			Action: security.WatchdogBlock, Reason: "review canceled", IsFailure: true,
			EvaluationID: d.EvaluationID, ErrorType: security.ErrorType(err), SafeSummary: security.SafeErrorSummary(err),
		}
	}
	// A pass, warning or replacement is usable only while the principal still
	// has access. Preserve the original decision and audit for a real block.
	if !security.Blocks(d.Action) {
		if err := g.CheckAccess(ctx); err != nil {
			return g.accessDenied(stage, err)
		}
	}
	return d
}

// ToolReview contains no original arguments, result or audit diagnostics.
// Rejected results must stay restricted in history and cannot cause delivery.
// Warning is temporary request context, not part of the transcript.
type ToolReview struct {
	Rejected    bool
	Replacement string
	Warning     string
}

func (g Gate) ReviewArguments(ctx context.Context, tool, args string) ToolReview {
	d := g.Evaluate(ctx, security.StageToolArgument, security.SourceToolArgument, args, tool)
	if !security.Blocks(d.Action) && d.Action != security.WatchdogFilter {
		return ToolReview{Warning: d.WarningNotice}
	}
	return g.rejectedArguments(tool, d)
}

func (g Gate) rejectedArguments(tool string, d security.WatchdogDecision) ToolReview {
	var replacement string
	if d.IsFailure {
		replacement = security.ReportRejection(g.log(), "安全审查失败：服务暂时不可用，该工具调用已被阻止", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("工具入参因安全审查服务异常被阻止: tool=%s eval_id=%s", tool, d.EvaluationID))
	} else {
		replacement = security.ReportRejection(g.log(), "安全审查拦截：该工具调用已被阻止", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("工具入参被安全控制拦截: tool=%s reason=%s eval_id=%s", tool, d.Reason, d.EvaluationID))
	}
	return ToolReview{Rejected: true, Replacement: replacement}
}

func (g Gate) ReviewResult(ctx context.Context, tool, content string) ToolReview {
	d := g.Evaluate(ctx, security.StageToolResult, security.SourceToolResult, content, tool)
	if !security.Blocks(d.Action) && d.Action != security.WatchdogFilter {
		return ToolReview{Warning: d.WarningNotice}
	}
	var isolated string
	switch {
	case d.IsFailure:
		isolated = security.ReportRejection(g.log(), "安全审查失败：服务暂时不可用，外部工具结果已隔离", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果因安全审查服务异常被隔离: tool=%s eval_id=%s", tool, d.EvaluationID))
	case d.Action == security.WatchdogFilter && d.SanitizedContent != "":
		isolated = d.SanitizedContent
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果被安全控制过滤脱敏: tool=%s category=%s eval_id=%s", tool, d.Classification.Category, d.EvaluationID))
	default:
		isolated = security.ReportRejection(g.log(), "安全审查拦截：外部工具结果已隔离", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果被安全控制拦截: tool=%s reason=%s eval_id=%s", tool, d.Reason, d.EvaluationID))
	}
	return ToolReview{Rejected: true, Replacement: isolated}
}

// ReviewReply inspects a complete draft. Always use the returned text: a
// filtered draft is replaced even when blocked is false. The caller still
// owns cancellation, retry, silence, deduplication and final delivery checks.
func (g Gate) ReviewReply(ctx context.Context, draft string) (text string, blocked bool) {
	d := g.Evaluate(ctx, security.StageModelOutput, security.SourceModelOutput, draft, "")
	return g.reviewedReply(draft, d)
}

func (g Gate) reviewedReply(draft string, d security.WatchdogDecision) (text string, blocked bool) {
	switch {
	case d.IsFailure:
		text = security.ReportRejection(g.log(), "安全审查失败：服务暂时不可用，模型输出已拦截", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出因安全审查服务异常被拦截: eval_id=%s", d.EvaluationID))
		return text, true
	case d.Action == security.WatchdogFilter && d.SanitizedContent != "":
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制过滤脱敏: category=%s eval_id=%s", d.Classification.Category, d.EvaluationID))
		return d.SanitizedContent, false
	case security.Blocks(d.Action) || d.Action == security.WatchdogFilter:
		text = security.ReportRejection(g.log(), "安全审查拦截：模型输出已拦截", d, g.session)
		g.log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制拦截: reason=%s eval_id=%s", d.Reason, d.EvaluationID))
		return text, true
	default:
		return draft, false
	}
}
