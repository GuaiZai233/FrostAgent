package llm

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestAgentPluginDialogueTurnUsage(t *testing.T) {
	for _, mode := range []string{"free cancel", "paid cancel", "paid success", "paid rejected"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cfg, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
			if err != nil {
				t.Fatal(err)
			}
			p := AgentPlugin{Scope: runtimescope.New(cfg, nil, nil), Security: security.NewController(t.TempDir())}
			var ledger *forwardLedger
			if strings.HasPrefix(mode, "paid") {
				if err := cfg.Update("BILLING_ENABLED", "true", false); err != nil {
					t.Fatal(err)
				}
				var fixture Engine
				ledger = trackForward(t, &fixture, func(n int32) {
					if n == 2 && mode == "paid rejected" {
						if err := p.Security.Access.Lock(security.Principal{Platform: "fixture", UserID: "actor"}, "test"); err != nil {
							t.Error(err)
						}
					}
				})
				p.BillingClient = fixture.BillingClient
			}
			model := &admissionSession{}
			model.model = "fixture-model"
			p.Security.SetMode(security.ControlModeAggressive)
			p.Security.SetClassifier(&mockGateClassifier{fn: func(check context.Context, x security.ClassificationInput) (security.ClassificationResult, error) {
				if x.Stage == security.StageModelOutput && model.calls.Load() == 2 && strings.HasSuffix(mode, "cancel") {
					cancel()
					<-check.Done()
				}
				return security.ClassificationResult{RiskLevel: security.RiskLevelNone, Category: security.RiskCategoryNone}, nil
			}})
			_, client, in := dialogueFixture(t, p, model)
			if ledger != nil {
				in.Billing = ledger.state
			}
			want := core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}
			if first := client.Dialogue(ctx, in, nil); first.Error != nil || first.Content == "" || first.Usage != want {
				t.Fatalf("first turn: %+v", first)
			}
			out := client.Dialogue(ctx, in, nil)
			if model.calls.Load() != 2 || out.Usage != want {
				t.Errorf("calls=%d second turn usage=%+v, want %+v", model.calls.Load(), out.Usage, want)
			}
			if ledger != nil && (ledger.commits.Load() != 2 || ledger.state.Usage().TotalTokens != 6) {
				t.Errorf("commits=%d ledger=%+v", ledger.commits.Load(), ledger.state.Usage())
			}
			switch mode {
			case "paid success":
				if out.Error != nil || out.Content == "" {
					t.Errorf("lost answer: %+v", out)
				}
			case "paid rejected":
				if out.Content != "" {
					t.Error("rejected draft returned")
				}
			default:
				if !out.Silent || !errors.Is(out.Error, context.Canceled) || out.Content != "" {
					t.Errorf("canceled review: %+v", out)
				}
			}
		})
	}
}

func TestAgentPluginDialogueBilling(t *testing.T) {
	for _, mode := range []string{"paid", "no client", "no ledger", "wrong payer", "filtered", "revoked", "disabled tool", "disabled during availability", "cancel during review", "cancel at handoff"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Update("BILLING_ENABLED", "true", false); err != nil {
				t.Fatal(err)
			}
			scope := runtimescope.New(cfg, nil, nil)
			var clientFixture Engine
			ledger := trackForward(t, &clientFixture, nil)
			p := AgentPlugin{Scope: scope, Security: security.NewController(t.TempDir()), Tools: new(toolruntime.Registry), BillingClient: clientFixture.BillingClient}
			if mode == "no client" {
				p.BillingClient = nil
			}
			var executions, ingress, args, results, drafts atomic.Int32
			disabled := strings.HasPrefix(mode, "disabled ")
			disable := func() {
				if err := cfg.Update(DisabledToolsKey, `["probe"]`, false); err != nil {
					t.Error(err)
				}
			}
			probe := admissionTool{injectionTool: injectionTool{"probe", func() (string, error) { executions.Add(1); return "tool data", nil }}, available: func() {
				if mode == "disabled during availability" && args.Load() > 0 {
					disable()
				}
			}}
			tools, err := PrepareNativeTools(p.Tools, "probe-owner", 1, func(context.Context, string) bool { return true }, probe)
			if err != nil {
				t.Fatal(err)
			}
			if err := tools.Publish(t.Context(), nil, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tools.Dispose)
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			p.Security.SetMode(security.ControlModeAggressive)
			p.Security.SetClassifier(&mockGateClassifier{fn: func(check context.Context, x security.ClassificationInput) (security.ClassificationResult, error) {
				level, category := security.RiskLevelNone, security.RiskCategoryNone
				switch x.Stage {
				case security.StageIngress:
					ingress.Add(1)
				case security.StageToolArgument:
					args.Add(1)
					if mode == "disabled tool" {
						disable()
					}
				case security.StageToolResult:
					results.Add(1)
				case security.StageModelOutput:
					drafts.Add(1)
					if mode == "cancel during review" {
						cancel()
						<-check.Done()
					}
					if mode == "filtered" {
						level, category = security.RiskLevelHigh, security.RiskCategoryPromptInjection
					}
					if mode == "revoked" {
						if err := p.Security.Access.Lock(x.Principal, "test"); err != nil {
							t.Error(err)
						}
					}
				}
				return security.ClassificationResult{RiskLevel: level, Category: category}, nil
			}})
			model := &admissionSession{caps: []string{"text", "tools"}}
			model.model = "fixture-model"
			model.respond = func(out *core.ChatResponse) {
				req := model.last.Load()
				switch model.calls.Load() {
				case 1:
					if len(req.Tools) != 1 || req.Tools[0].Name != "probe" {
						t.Errorf("catalog=%v", req.Tools)
					}
					out.Message = injectionCalls("probe").Message
				case 2:
					last := req.Messages[len(req.Messages)-1]
					if disabled && len(req.Tools) != 0 {
						t.Error("disabled tool re-advertised")
					}
					if last.Role != core.RoleTool || last.ToolCallID != "probe" || (last.Content == "tool data") == disabled {
						t.Error("incorrect result returned to model")
					}
					out.Message.Content = strings.Repeat("answer", 700)
				default:
					t.Error("unexpected extra request")
				}
			}
			_, agent, in := dialogueFixture(t, p, model)
			in.Billing = ledger.state
			if mode == "wrong payer" {
				in.Actor.UserID = "someone-else"
			}
			if mode == "no ledger" {
				in.Billing = nil
			}
			var chunks []string
			out := agent.Dialogue(ctx, in, func(_ context.Context, text string) error {
				if ledger.commits.Load() != 2 || drafts.Load() != 1 {
					t.Error("early output")
				}
				chunks = append(chunks, text)
				if mode == "cancel at handoff" {
					cancel()
				}
				return nil
			})
			if mode == "no ledger" || mode == "wrong payer" || mode == "no client" {
				if !errors.Is(out.Error, pluginlife.ErrOperation) || ledger.holds.Load() != 0 || len(chunks) != 0 || model.calls.Load() != 0 {
					t.Fatalf("missing billing accepted: %+v", out)
				}
				return
			}
			if model.calls.Load() != 2 || ledger.holds.Load() != 2 || ledger.commits.Load() != 2 || ledger.releases.Load() != 0 || out.Usage.TotalTokens != 6 || ledger.state.Usage().TotalTokens != 6 {
				t.Fatalf("calls=%d holds=%d commits=%d result=%+v", model.calls.Load(), ledger.holds.Load(), ledger.commits.Load(), out)
			}
			wantTools := int32(1)
			if disabled {
				wantTools = 0
			}
			if executions.Load() != wantTools || args.Load() != 1 || ingress.Load() != 1 || drafts.Load() != 1 || results.Load() != 1 {
				t.Errorf("tools=%d ingress=%d args=%d results=%d drafts=%d", executions.Load(), ingress.Load(), args.Load(), results.Load(), drafts.Load())
			}
			switch mode {
			case "revoked":
				if len(chunks) != 0 || strings.Contains(out.Content, "answer") {
					t.Fatal("revoked draft escaped")
				}
			case "cancel during review", "cancel at handoff":
				wantChunks := 0
				if mode == "cancel at handoff" {
					wantChunks = 1
				}
				if len(chunks) != wantChunks || out.Content != "" || !errors.Is(out.Error, context.Canceled) {
					t.Fatal("late answer or missing cancellation")
				}
			default:
				want := strings.Repeat("answer", 700)
				if mode == "filtered" {
					want = security.SanitizedMessageForCategory(security.RiskCategoryPromptInjection)
				}
				if out.Error != nil || out.Content != want || strings.Join(chunks, "") != want {
					t.Fatalf("wrong output length=%d chunks=%d error=%v", len(out.Content), len(chunks), out.Error)
				}
			}
		})
	}
}
