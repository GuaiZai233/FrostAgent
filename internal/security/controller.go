package security

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"math"
	"path/filepath"
	"sync/atomic"
	"time"
)

var (
	ErrLocked         = errors.New("principal is globally locked")
	ErrBlocked        = errors.New("content blocked by watchdog")
	ErrBanUserSuccess = errors.New("ban_user: user banned successfully")
)

const (
	BanUserToolName    = "ban_user"
	RejectInspectorMsg = "安全审查拦截：不合适的内容"
	RejectGatewayMsg   = "安全访问拒绝：您已被封禁，请联系管理员"
	RejectFailureMsg   = "安全审查失败：服务暂时不可用，请稍后重试"
)

type Controller struct {
	Access   *AccessStore
	Watchdog *Watchdog
	Audit    *AuditStore
	mode     *atomic.Pointer[ControlMode]
}

// WithStateLock serializes whole-state restore with access mutations and audit
// appends performed through this process-wide controller.
func (c *Controller) WithStateLock(fn func() error) error {
	c.Access.mu.Acquire(context.Background(), math.MaxInt64)
	defer c.Access.mu.Release(math.MaxInt64)
	if err := c.Audit.mu.Acquire(context.Background(), 1); err != nil {
		return err
	}
	defer c.Audit.mu.Release(1)
	return fn()
}

func NewController(dataDir string) *Controller {
	access := NewAccessStore(filepath.Join(dataDir, "security_access.json"))
	audit := NewAuditStore(filepath.Join(dataDir, "security_audit.jsonl"), 1000)
	var modePtr atomic.Pointer[ControlMode]
	defaultMode := ControlModeSimple
	modePtr.Store(&defaultMode)
	return &Controller{
		Access:   access,
		Audit:    audit,
		Watchdog: NewWatchdog(access, audit),
		mode:     &modePtr,
	}
}

func NewControllerSQL(db *storage.DB) *Controller {
	access := NewSQLAccessStore(db)
	audit := NewSQLAuditStore(db, 1000)
	var modePtr atomic.Pointer[ControlMode]
	defaultMode := ControlModeSimple
	modePtr.Store(&defaultMode)
	return &Controller{Access: access, Audit: audit, Watchdog: NewWatchdog(access, audit), mode: &modePtr}
}

// Mode returns the active security control mode. Unset or nil modes default to ControlModeSimple.
func (c *Controller) Mode() ControlMode {
	if c == nil || c.mode == nil {
		return ControlModeSimple
	}
	m := c.mode.Load()
	if m == nil {
		return ControlModeSimple
	}
	return *m
}

// SetMode updates the active security control mode atomically across all runtimes sharing this controller.
func (c *Controller) SetMode(m ControlMode) {
	if c == nil {
		return
	}
	parsed := ParseControlMode(string(m))
	if c.mode == nil {
		var modePtr atomic.Pointer[ControlMode]
		c.mode = &modePtr
	}
	c.mode.Store(&parsed)
}

func (c *Controller) ClassifierTimeout() time.Duration {
	if c != nil && c.Watchdog != nil {
		return c.Watchdog.ClassifierTimeout()
	}
	return DefaultClassifierTimeout
}

func (c *Controller) SetClassifierTimeout(d time.Duration) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetClassifierTimeout(d)
	}
}

func (c *Controller) SetClassifier(classifier Classifier) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetClassifier(classifier)
	}
}

func (c *Controller) SetLLMProvider(provider core.LLMProvider, model string) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetLLMProvider(provider, model)
	}
}

func (c *Controller) SetLLMProviderWithTimeout(provider core.LLMProvider, model string, timeout time.Duration) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetLLMProviderWithTimeout(provider, model, timeout)
	}
}

func (c *Controller) SetInstanceProvider(instanceID string, provider core.LLMProvider, model string) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetInstanceProvider(instanceID, provider, model)
	}
}

func (c *Controller) SetInstanceProviderWithTimeout(instanceID string, provider core.LLMProvider, model string, timeout time.Duration) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetInstanceProviderWithTimeout(instanceID, provider, model, timeout)
	}
}

func (c *Controller) SetInstanceClassifier(instanceID string, classifier Classifier) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.SetInstanceClassifier(instanceID, classifier)
	}
}

func (c *Controller) RemoveInstanceProvider(instanceID string) {
	if c != nil && c.Watchdog != nil {
		c.Watchdog.RemoveInstanceProvider(instanceID)
	}
}

// ForRuntime creates a scoped runtime Controller sharing global AccessStore and AuditStore,
// with a dedicated Watchdog using the given provider without mutating the parent Controller.
func (c *Controller) ForRuntime(provider core.LLMProvider, model string) *Controller {
	return c.ForRuntimeWithTimeout(provider, model, c.ClassifierTimeout())
}

// ForRuntimeWithTimeout creates a scoped runtime Controller with an explicit timeout.
func (c *Controller) ForRuntimeWithTimeout(provider core.LLMProvider, model string, timeout time.Duration) *Controller {
	if c == nil {
		return nil
	}
	wd := NewWatchdog(c.Access, c.Audit)
	if timeout > 0 {
		wd.SetClassifierTimeout(timeout)
	}
	if provider != nil {
		wd.SetLLMProviderWithTimeout(provider, model, timeout)
	}
	return &Controller{
		Access:   c.Access,
		Audit:    c.Audit,
		Watchdog: wd,
		mode:     c.mode,
	}
}

// ForInstance registers the instance provider on the shared controller and returns a scoped
// runtime Controller sharing global AccessStore and AuditStore.
func (c *Controller) ForInstance(instanceID string, provider core.LLMProvider, model string) *Controller {
	return c.ForInstanceWithTimeout(instanceID, provider, model, c.ClassifierTimeout())
}

// ForInstanceWithTimeout registers the instance provider with an explicit timeout and returns a scoped runtime Controller.
func (c *Controller) ForInstanceWithTimeout(instanceID string, provider core.LLMProvider, model string, timeout time.Duration) *Controller {
	if c == nil {
		return nil
	}
	if instanceID != "" {
		c.SetInstanceProviderWithTimeout(instanceID, provider, model, timeout)
	}
	wd := NewWatchdog(c.Access, c.Audit)
	if timeout > 0 {
		wd.SetClassifierTimeout(timeout)
	}
	if provider != nil {
		wd.SetLLMProviderWithTimeout(provider, model, timeout)
	}
	return &Controller{
		Access:   c.Access,
		Audit:    c.Audit,
		Watchdog: wd,
		mode:     c.mode,
	}
}

func NewControllerWithProvider(dataDir string, provider core.LLMProvider, model string) *Controller {
	ctrl := NewController(dataDir)
	ctrl.SetLLMProvider(provider, model)
	return ctrl
}

// GateIngress applies the global lock before any stateful ingress processing,
// then evaluates user-controlled content. Store failures are fail-closed.
func (c *Controller) CheckAccess(p Principal) error {
	return c.CheckAccessContext(context.Background(), p)
}

func (c *Controller) CheckAccessContext(ctx context.Context, p Principal) error {
	if c == nil {
		return nil
	}
	if c.Access == nil {
		return errors.New("access control unavailable")
	}
	locked, _, err := c.Access.isLockedContext(ctx, p)
	if err != nil {
		return err
	}
	if locked {
		return ErrLocked
	}
	return nil
}

func (c *Controller) Lock(p Principal, reason string) error {
	return c.LockWithMeta(p, reason, AuditEvent{Stage: StageIngress, Source: SourceUserDirect})
}

func (c *Controller) LockWithMeta(p Principal, reason string, meta AuditEvent) error {
	if c == nil || c.Access == nil {
		return errors.New("access control unavailable")
	}
	if err := c.Access.Lock(p, reason); err != nil {
		return err
	}
	if c.Audit != nil {
		if meta.ID == "" {
			meta.ID = GenerateEvaluationID(StageToolResult)
		}
		if meta.Stage == "" {
			meta.Stage = StageToolResult
		}
		if meta.Source == "" {
			meta.Source = SourceToolResult
		}
		meta.Principal = p
		meta.Action = WatchdogLock
		meta.Reason = reason
		meta.Hash = ContentHash(reason)
		_ = c.Audit.Append(meta)
	}
	return nil
}

func (c *Controller) Unlock(p Principal) error {
	if c == nil || c.Access == nil {
		return errors.New("access control unavailable")
	}
	if err := c.Access.Unlock(p); err != nil {
		return err
	}
	if c.Audit != nil {
		_ = c.Audit.Append(AuditEvent{Principal: p, Stage: StageIngress, Source: SourceUserDirect, Action: WatchdogPass, Reason: "manual unlock", Hash: ContentHash(p.Key())})
	}
	return nil
}

func (c *Controller) GateIngress(p Principal, content string, meta AuditEvent) WatchdogDecision {
	return c.GateIngressWithContext(context.Background(), p, content, meta)
}

func (c *Controller) GateIngressWithContext(ctx context.Context, p Principal, content string, meta AuditEvent) WatchdogDecision {
	if c == nil {
		return WatchdogDecision{Action: WatchdogPass}
	}
	if meta.ID == "" {
		meta.ID = GenerateEvaluationID(StageIngress)
	}
	if c.Access == nil {
		logs.Error(logs.SYSTEM, fmt.Sprintf("安全控制网关未配置 (Fail-Closed): error_type=unconfigured reason=access store is nil eval_id=%s", meta.ID))
		return WatchdogDecision{
			Action:       WatchdogBlock,
			Reason:       "security control unavailable",
			IsFailure:    true,
			EvaluationID: meta.ID,
			ErrorType:    "unconfigured",
			SafeSummary:  "access store is nil",
		}
	}
	locked, record, err := c.Access.IsLocked(p)
	if err != nil {
		logs.Error(logs.SYSTEM, fmt.Sprintf("安全控制状态异常 (Fail-Closed): principal=%s error_type=%s reason=%s eval_id=%s", p.Key(), ErrorType(err), SafeErrorSummary(err), meta.ID))
		return WatchdogDecision{
			Action:       WatchdogBlock,
			Reason:       fmt.Sprintf("access-control state unavailable: %s", SafeErrorSummary(err)),
			IsFailure:    true,
			EvaluationID: meta.ID,
			ErrorType:    ErrorType(err),
			SafeSummary:  SafeErrorSummary(err),
		}
	}
	if locked {
		meta.Principal = p
		meta.Stage = StageIngress
		meta.Source = SourceUserDirect
		meta.Action = WatchdogBlock
		meta.Reason = record.Reason
		meta.Hash = ContentHash(content)
		if c.Audit != nil {
			_ = c.Audit.Append(meta)
		}
		return WatchdogDecision{Action: WatchdogBlock, Reason: ErrLocked.Error(), Event: meta, EvaluationID: meta.ID}
	}

	// In off and simple modes, skip all semantic security gateway evaluation.
	if c.Mode() != ControlModeAggressive {
		return WatchdogDecision{Action: WatchdogPass, EvaluationID: meta.ID}
	}

	if c.Watchdog == nil {
		logs.Error(logs.SYSTEM, fmt.Sprintf("安全控制网关未配置 (Fail-Closed): error_type=unconfigured reason=watchdog is nil eval_id=%s", meta.ID))
		return WatchdogDecision{
			Action:       WatchdogBlock,
			Reason:       "security control unavailable",
			IsFailure:    true,
			EvaluationID: meta.ID,
			ErrorType:    "unconfigured",
			SafeSummary:  "watchdog is nil",
		}
	}
	return c.Watchdog.EvaluateWithContext(ctx, p, StageIngress, SourceUserDirect, content, meta)
}

// GateIngressDryRun evaluates ingress content without mutating AccessStore strikes/locks or AuditStore.
func (c *Controller) GateIngressDryRun(p Principal, content string, meta AuditEvent) WatchdogDecision {
	if c == nil {
		return WatchdogDecision{Action: WatchdogPass}
	}
	if meta.ID == "" {
		meta.ID = GenerateEvaluationID(StageIngress)
	}
	if c.Access == nil {
		return WatchdogDecision{Action: WatchdogBlock, Reason: "security control unavailable"}
	}
	locked, record, err := c.Access.IsLocked(p)
	if err != nil {
		return WatchdogDecision{Action: WatchdogBlock, Reason: "access-control state unavailable"}
	}
	if locked {
		meta.Principal = p
		meta.Stage = StageIngress
		meta.Source = SourceUserDirect
		meta.Action = WatchdogBlock
		meta.Reason = record.Reason
		meta.Hash = ContentHash(content)
		return WatchdogDecision{Action: WatchdogBlock, Reason: ErrLocked.Error(), Event: meta, EvaluationID: meta.ID}
	}

	// In off and simple modes, skip all semantic security gateway evaluation.
	if c.Mode() != ControlModeAggressive {
		return WatchdogDecision{Action: WatchdogPass, EvaluationID: meta.ID}
	}

	if c.Watchdog == nil {
		return WatchdogDecision{Action: WatchdogBlock, Reason: "security control unavailable"}
	}
	return c.Watchdog.EvaluateDryRun(p, StageIngress, SourceUserDirect, content, meta)
}

// Evaluate passes content to the underlying Watchdog with explicit stage and provenance source.
func (c *Controller) Evaluate(p Principal, stage WatchdogStage, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	return c.EvaluateWithContext(context.Background(), p, stage, source, content, meta)
}

func (c *Controller) EvaluateWithContext(ctx context.Context, p Principal, stage WatchdogStage, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	if c == nil {
		return WatchdogDecision{Action: WatchdogPass}
	}
	if meta.ID == "" {
		meta.ID = GenerateEvaluationID(stage)
	}
	// In off and simple modes, skip semantic evaluation completely.
	if c.Mode() != ControlModeAggressive {
		return WatchdogDecision{Action: WatchdogPass, EvaluationID: meta.ID}
	}
	if c.Watchdog == nil {
		return WatchdogDecision{
			Action:       WatchdogBlock,
			Reason:       "security control unavailable",
			IsFailure:    true,
			EvaluationID: meta.ID,
			ErrorType:    "unconfigured",
			SafeSummary:  "watchdog is nil",
		}
	}
	return c.Watchdog.EvaluateWithContext(ctx, p, stage, source, content, meta)
}

// EvaluateDryRun evaluates content with the underlying Watchdog without mutating AccessStore or AuditStore.
func (c *Controller) EvaluateDryRun(p Principal, stage WatchdogStage, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	if c == nil {
		return WatchdogDecision{Action: WatchdogPass}
	}
	if meta.ID == "" {
		meta.ID = GenerateEvaluationID(stage)
	}
	// In off and simple modes, skip semantic evaluation completely.
	if c.Mode() != ControlModeAggressive {
		return WatchdogDecision{Action: WatchdogPass, EvaluationID: meta.ID}
	}
	if c.Watchdog == nil {
		return WatchdogDecision{Action: WatchdogBlock, Reason: "security control unavailable"}
	}
	return c.Watchdog.EvaluateDryRun(p, stage, source, content, meta)
}

// EvaluateContext evaluates indirect context (such as quoted reply context or group running summary)
// at StageIngress with the given non-direct provenance source. If high-risk content is detected,
// it is blocked and audited without striking or locking the requesting principal.
func (c *Controller) EvaluateContext(p Principal, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	return c.Evaluate(p, StageIngress, source, content, meta)
}

// EvaluateContextWithContext evaluates indirect context with the provided caller context.
func (c *Controller) EvaluateContextWithContext(ctx context.Context, p Principal, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	return c.EvaluateWithContext(ctx, p, StageIngress, source, content, meta)
}

// EvaluateContextDryRun evaluates indirect context in dry-run mode.
func (c *Controller) EvaluateContextDryRun(p Principal, source WatchdogSource, content string, meta AuditEvent) WatchdogDecision {
	return c.EvaluateDryRun(p, StageIngress, source, content, meta)
}

func Blocks(action WatchdogAction) bool {
	return action == WatchdogBlock || action == WatchdogStrike || action == WatchdogLock
}

// IsLocked checks whether the principal is currently locked in the access store.
func (c *Controller) IsLocked(p Principal) bool {
	if c == nil || c.Access == nil {
		return false
	}
	locked, _, err := c.Access.IsLocked(p)
	return err == nil && locked
}

// RejectMessage returns the safe summary for a blocked security decision.
// The caller records it with ReportRejection in the owning instance's log store.
// If the principal is locked (in AccessStore, via WatchdogLock action, or with ErrLocked reason),
// it returns RejectGatewayMsg. If the block is due to classifier/infrastructure failure (IsFailure),
// it returns RejectFailureMsg. Otherwise, it returns RejectInspectorMsg.
func (c *Controller) RejectMessage(p Principal, decision WatchdogDecision) string {
	if c != nil && c.IsLocked(p) {
		return RejectGatewayMsg
	}
	if decision.Action == WatchdogLock || decision.Reason == ErrLocked.Error() {
		return RejectGatewayMsg
	}
	if decision.IsFailure {
		return RejectFailureMsg
	}
	return RejectInspectorMsg
}

// ReportRejection keeps decision diagnostics in the owning store, including the
// evaluation ID needed to correlate classifier and access-control diagnostics.
func ReportRejection(store *logs.Store, summary string, decision WatchdogDecision, traceID ...string) string {
	return store.ReportError(logs.SYSTEM, summary, fmt.Errorf("action=%s reason=%s error_type=%s detail=%s eval_id=%s",
		decision.Action, decision.Reason, decision.ErrorType, decision.SafeSummary, decision.EvaluationID), traceID...)
}
