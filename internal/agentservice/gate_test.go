package agentservice

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

type classifierFunc func(context.Context, security.ClassificationInput) (security.ClassificationResult, error)

func (f classifierFunc) Classify(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
	return f(ctx, in)
}

func TestGateRechecksPrincipalAndPolicy(t *testing.T) {
	controller := security.NewController(t.TempDir())
	actor := security.Principal{Platform: "onebot", UserID: "fixture-actor"}
	canonical := security.Principal{Platform: "qq", UserID: actor.UserID}
	gate := NewGate(controller, logs.New("fixture", "test", 100), actor, "fixture", "session", false)
	calls := 0
	controller.SetClassifier(classifierFunc(func(_ context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
		calls++
		if in.Principal != canonical || in.Instance != "fixture" || in.Session != "session" || in.EvaluationID == "" {
			t.Fatalf("wrong classification metadata: %+v", in)
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelMedium, Category: security.RiskCategoryPromptInjection}, nil
	}))
	for _, mode := range []security.ControlMode{security.ControlModeOff, security.ControlModeSimple, security.ControlModeAggressive} {
		controller.SetMode(mode)
		if got := gate.ReviewArguments(t.Context(), security.BanUserToolName, "{}"); got != (ToolReview{}) {
			t.Fatalf("unexpected semantic check of ban tool in %s: %+v", mode, got)
		}
		if err := controller.Access.Lock(canonical, "fixture"); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(gate.CheckAccess(t.Context()), security.ErrLocked) {
			t.Fatalf("did not observe new lock in %s", mode)
		}
		if d := gate.Evaluate(t.Context(), security.StageToolResult, security.SourceToolResult, "data", security.BanUserToolName); d.Action != security.WatchdogBlock || d.IsFailure || d.EvaluationID == "" {
			t.Fatalf("lock bypassed or reported as an outage in %s: %+v", mode, d)
		}
		if err := controller.Access.Unlock(canonical); err != nil {
			t.Fatal(err)
		}
		got := gate.ReviewArguments(t.Context(), "fixture_tool", "{}")
		want := ToolReview{}
		if mode == security.ControlModeAggressive {
			want.Warning = security.MediumRiskWarningNotice
		}
		if got != want {
			t.Fatalf("%s review: %+v", mode, got)
		}
	}
	if calls != 1 {
		t.Fatalf("unexpected classification count: %d", calls)
	}
	events, err := controller.Audit.List(10)
	if err != nil || len(events) != 1 || events[0].Principal != canonical || events[0].Stage != security.StageToolArgument || events[0].Tool != "fixture_tool" {
		t.Fatalf("audit=%+v err=%v", events, err)
	}
}

func TestGateMockAndPrivateDiagnostics(t *testing.T) {
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	controller.SetClassifier(classifierFunc(func(context.Context, security.ClassificationInput) (security.ClassificationResult, error) {
		return security.ClassificationResult{RiskLevel: security.RiskLevelCritical, Category: security.RiskCategoryPromptInjection, Reason: "private-diagnostic"}, nil
	}))
	actor := security.Principal{Platform: "fixture", UserID: "fixture-actor"}
	gate := NewGate(controller, logs.New("fixture", "test", 100), actor, "fixture", "session", true)
	const raw = "private-draft"
	for range 4 {
		if d := gate.Evaluate(t.Context(), security.StageIngress, security.SourceUserDirect, raw, ""); d.Action != security.WatchdogBlock || d.IsFailure {
			t.Fatalf("mock bypassed review: %+v", d)
		}
	}
	text, blocked := gate.ReviewReply(t.Context(), raw)
	args := gate.ReviewArguments(t.Context(), "fixture_tool", raw)
	result := gate.ReviewResult(t.Context(), "fixture_tool", raw)
	if !blocked || !args.Rejected || !result.Rejected {
		t.Fatal("critical content passed review")
	}
	for _, safe := range []string{text, args.Replacement, result.Replacement} {
		if !strings.Contains(safe, "Ref_ID:") || strings.Contains(safe, raw) || strings.Contains(safe, "private-diagnostic") {
			t.Fatalf("unsafe rejection: %q", safe)
		}
	}
	if locked, record, err := controller.Access.IsLocked(actor); err != nil || locked || record.LastBlockedHash != "" || len(record.StrikeTimes) != 0 {
		t.Fatalf("mock changed access state: %+v, %v", record, err)
	}
	if events, err := controller.Audit.List(10); err != nil || len(events) != 0 {
		t.Fatalf("mock audit: %+v, %v", events, err)
	}
}

func TestGateDiscardsLateClassification(t *testing.T) {
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	actor := security.Principal{Platform: "fixture", UserID: "fixture-actor"}
	gate := NewGate(controller, logs.New("fixture", "test", 100), actor, "fixture", "session", false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.SetClassifier(classifierFunc(func(context.Context, security.ClassificationInput) (security.ClassificationResult, error) {
		cancel()
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
	}))
	if text, blocked := gate.ReviewReply(ctx, "late-draft"); ctx.Err() == nil || !blocked || strings.Contains(text, "late-draft") {
		t.Fatalf("accepted a reply after cancellation: %q, blocked=%t", text, blocked)
	}
}

func TestGateUnavailableFailsClosed(t *testing.T) {
	actor := security.Principal{Platform: "fixture", UserID: "fixture-actor"}
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	log := logs.New("fixture", "test", 100)
	gate := NewGate(controller, log, actor, "fixture", "session", false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(gate.CheckAccess(ctx), context.Canceled) {
		t.Fatal("canceled access check admitted")
	}
	if text, blocked := gate.ReviewReply(ctx, "unreviewed"); !blocked || strings.Contains(text, "unreviewed") {
		t.Fatal("canceled reply admitted")
	}
	for reason, check := range map[string]Gate{
		"zero":            {},
		"no controller":   NewGate(nil, log, actor, "fixture", "session", false),
		"invalid actor":   NewGate(controller, log, security.Principal{}, "fixture", "session", false),
		"no access store": NewGate(&security.Controller{}, log, actor, "fixture", "session", false),
		"no classifier":   gate,
	} {
		d := check.Evaluate(t.Context(), security.StageModelOutput, security.SourceModelOutput, "data", "")
		if !d.IsFailure || d.Action != security.WatchdogBlock || !strings.HasPrefix(d.EvaluationID, "eval_model_output_") {
			t.Fatalf("%s: %+v", reason, d)
		}
	}
	if locked, record, err := controller.Access.IsLocked(actor); err != nil || locked || record.LastBlockedHash != "" || len(record.StrikeTimes) != 0 {
		t.Fatalf("outage changed access state: %+v, %v", record, err)
	}
}
