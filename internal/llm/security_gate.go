package llm

import (
	"context"
	"errors"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

var ErrBanUserSuccess = security.ErrBanUserSuccess

func (e *Engine) securityAccess(run RunContext) error {
	if e.Security == nil {
		return nil
	}
	p, err := runPrincipal(run)
	if err != nil {
		return err
	}
	return e.Security.CheckAccess(p)
}

// securityAccessContext is securityAccess bound to ctx: the access store may
// wait on a database connection, and callers with a deadline (subagent runs)
// must not be held past it. An unfinished lookup fails closed with ctx's error.
func (e *Engine) securityAccessContext(ctx context.Context, run RunContext) error {
	if e.Security == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("access check panic: %v", r)
			}
		}()
		done <- e.securityAccess(run)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func runPrincipal(run RunContext) (security.Principal, error) {
	platform := run.ActorPlatform
	if platform == "" {
		platform = run.RouteScope.Platform
	}
	return security.NewPrincipal(platform, run.ActorUserID)
}

func (e *Engine) securityEvaluate(run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) (bool, security.WatchdogDecision) {
	return e.securityEvaluateContext(e.Context(), run, stage, source, content, tool)
}

// securityEvaluateContext is securityEvaluate with the classifier call bound
// to ctx. Callers with their own deadline, such as subagent runs, use it so a
// slow classifier cannot hold them past that deadline. A cut-short review
// fails closed like any other classifier failure.
func (e *Engine) securityEvaluateContext(ctx context.Context, run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) (bool, security.WatchdogDecision) {
	if e.Security == nil {
		return false, security.WatchdogDecision{}
	}
	if accessErr := e.securityAccessContext(ctx, run); accessErr != nil {
		evalID := security.GenerateEvaluationID(stage)
		if errors.Is(accessErr, security.ErrLocked) {
			return true, security.WatchdogDecision{
				Action:       security.WatchdogBlock,
				Reason:       "access denied / locked",
				EvaluationID: evalID,
			}
		}
		errType := security.ErrorType(accessErr)
		safeSummary := security.SafeErrorSummary(accessErr)
		p, pErr := runPrincipal(run)
		if pErr == nil {
			e.Log().Error(logs.SYSTEM, fmt.Sprintf("安全控制存储状态异常 (Fail-Closed): principal=%s error_type=%s reason=%s eval_id=%s", p.Key(), errType, safeSummary, evalID))
		} else {
			e.Log().Error(logs.SYSTEM, fmt.Sprintf("安全控制存储状态异常 (Fail-Closed): error_type=%s reason=%s eval_id=%s", errType, safeSummary, evalID))
		}
		return true, security.WatchdogDecision{
			Action:       security.WatchdogBlock,
			Reason:       fmt.Sprintf("access control unavailable: %s", safeSummary),
			IsFailure:    true,
			EvaluationID: evalID,
			ErrorType:    errType,
			SafeSummary:  safeSummary,
		}
	}

	// In off and simple modes, or for the ban_user tool in all modes, bypass semantic watchdog evaluation completely.
	if e.Security.Mode() != security.ControlModeAggressive || tool == security.BanUserToolName {
		return false, security.WatchdogDecision{Action: security.WatchdogPass}
	}

	if e.Security.Watchdog == nil {
		evalID := security.GenerateEvaluationID(stage)
		e.Log().Error(logs.SYSTEM, fmt.Sprintf("安全控制网关未配置 (Fail-Closed): error_type=unconfigured reason=watchdog is nil eval_id=%s", evalID))
		return true, security.WatchdogDecision{
			Action:       security.WatchdogBlock,
			Reason:       "watchdog unconfigured",
			IsFailure:    true,
			EvaluationID: evalID,
			ErrorType:    "unconfigured",
			SafeSummary:  "watchdog is nil",
		}
	}
	p, err := runPrincipal(run)
	if err != nil {
		evalID := security.GenerateEvaluationID(stage)
		errType := security.ErrorType(err)
		safeSummary := security.SafeErrorSummary(err)
		e.Log().Error(logs.SYSTEM, fmt.Sprintf("安全控制状态异常 (Fail-Closed): error_type=%s reason=%s eval_id=%s", errType, safeSummary, evalID))
		return true, security.WatchdogDecision{
			Action:       security.WatchdogBlock,
			Reason:       "invalid principal",
			IsFailure:    true,
			EvaluationID: evalID,
			ErrorType:    errType,
			SafeSummary:  safeSummary,
		}
	}
	instance := e.InstanceID
	if instance == "" {
		instance = run.InstanceID
	}
	var decision security.WatchdogDecision
	if run.Mock {
		decision = e.Security.Watchdog.EvaluateDryRunWithContext(ctx, p, stage, source, content, security.AuditEvent{
			Instance: instance, Session: run.SessionID, Tool: tool,
		})
	} else {
		decision = e.Security.Watchdog.EvaluateWithContext(ctx, p, stage, source, content, security.AuditEvent{
			Instance: instance, Session: run.SessionID, Tool: tool,
		})
	}
	return security.Blocks(decision.Action), decision
}

func (e *Engine) securityBlocks(run RunContext, stage security.WatchdogStage, source security.WatchdogSource, content, tool string) bool {
	blocked, _ := e.securityEvaluate(run, stage, source, content, tool)
	return blocked
}

// isolatedToolResult replaces a tool result the result security check rejected
// with the model-facing isolation notice and logs the outcome. Callers must
// keep the history record restricted whenever they use it.
func (e *Engine) isolatedToolResult(toolName, sessionID string, decision security.WatchdogDecision) string {
	var isolated string
	switch {
	case decision.IsFailure:
		isolated = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，外部工具结果已隔离", decision, sessionID)
		e.Log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果因安全审查服务异常被隔离: tool=%s eval_id=%s", toolName, decision.EvaluationID))
	case decision.Action == security.WatchdogFilter && decision.SanitizedContent != "":
		isolated = decision.SanitizedContent
		e.Log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果被安全控制过滤脱敏: tool=%s category=%s eval_id=%s", toolName, decision.Classification.Category, decision.EvaluationID))
	default:
		isolated = security.ReportRejection(e.Log(), "安全审查拦截：外部工具结果已隔离", decision, sessionID)
		e.Log().Warn(logs.SYSTEM, fmt.Sprintf("工具结果被安全控制拦截: tool=%s reason=%s eval_id=%s", toolName, decision.Reason, decision.EvaluationID))
	}
	return isolated
}
