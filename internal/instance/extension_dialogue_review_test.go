//go:build plugins

package instance

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

type dialogueClassifier func(security.ClassificationInput) security.RiskLevel

func (c dialogueClassifier) Classify(ctx context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
	if _, ok := pluginlife.ServiceCallerFromContext(ctx); ok {
		return security.ClassificationResult{}, pluginlife.ErrOperation
	}
	level := c(in)
	category := security.RiskCategoryNone
	if level != security.RiskLevelNone {
		category = security.RiskCategoryPromptInjection
	}
	return security.ClassificationResult{RiskLevel: level, Category: category, Reason: "test"}, nil
}

func TestPluginDialogueTypeScriptReview(t *testing.T) {
	for _, phase := range []string{"ingress", "arguments", "result", "disabled", "revoked", "hidden", "invalid batch", "output"} {
		t.Run(phase, func(t *testing.T) {
			var calls, args, results atomic.Int32
			var revoked atomic.Bool
			filtered := security.SanitizedMessageForCategory(security.RiskCategoryPromptInjection)
			rt, client, _ := dialogueWithTestModel(t, func(_ context.Context, req core.ChatRequest) *core.ChatResponse {
				if calls.Add(1) == 1 {
					if phase == "ingress" && req.Messages[len(req.Messages)-1].Content != filtered {
						t.Error("unfiltered input reached guest model")
					}
					out := taskQuery("first")
					out.Message.ToolCalls[0].Function = core.ToolCallFunction{Name: "fixture_note", Arguments: `{"note":"data"}`}
					if phase == "invalid batch" {
						out.Message.ToolCalls = append(out.Message.ToolCalls, out.Message.ToolCalls[0])
					}
					return out
				}
				last := req.Messages[len(req.Messages)-1]
				if last.Role != core.RoleTool || last.ToolCallID != "first" || phase == "result" && last.Content != filtered {
					t.Error("wrong tool continuation")
				}
				if phase == "arguments" && strings.Contains(last.Content.(string), `"count"`) {
					t.Error("rejected argument produced an actual tool result")
				}
				out := taskAnswer("")
				out.Message.Content = []core.ContentPart{{Type: "text", Text: "part"}, {Type: "text", Text: "two"}}
				return out
			})
			h := attachDialogueTool(t, rt, adapterConsumerOptions{session: func(_ context.Context, _, _, _ string) bool {
				return phase != "hidden" && !revoked.Load()
			}})
			rt.security.SetMode(security.ControlModeAggressive)
			rt.security.SetClassifier(dialogueClassifier(func(in security.ClassificationInput) security.RiskLevel {
				switch in.Stage {
				case security.StageIngress:
					if phase == "ingress" {
						return security.RiskLevelHigh
					}
				case security.StageToolArgument:
					args.Add(1)
					if phase == "arguments" {
						return security.RiskLevelHigh
					}
					if phase == "disabled" {
						if err := rt.Scope.Config.Update("DISABLED_TOOLS", `["fixture_note"]`, false); err != nil {
							t.Error(err)
						}
					}
				case security.StageToolResult:
					results.Add(1)
					if phase == "revoked" {
						revoked.Store(true)
					}
					if phase == "result" {
						return security.RiskLevelHigh
					}
				case security.StageModelOutput:
					if in.Content != "part\ntwo" {
						t.Error("partial output review")
					}
					if phase == "output" {
						return security.RiskLevelCritical
					}
				}
				return security.RiskLevelNone
			}))
			var streamed strings.Builder
			out := client.Dialogue(t.Context(), dialogueRequestFor(phase), func(_ context.Context, text string) error {
				streamed.WriteString(text)
				return nil
			})
			writes := len(h.noteList())
			if phase == "disabled" || phase == "revoked" || phase == "hidden" || phase == "invalid batch" {
				if out.Error == nil || out.Content != "" || streamed.Len() != 0 || calls.Load() != 1 || out.Usage.TotalTokens != 5 || (writes == 1) != (phase == "revoked") {
					t.Fatalf("denial: %+v model calls=%d notes=%d", out, calls.Load(), writes)
				}
				return
			}
			if args.Load() != 1 || calls.Load() != 2 || out.Error != nil || (phase == "arguments") != (writes == 0) || int(results.Load()) != writes {
				t.Fatalf("bad execution: %+v args=%d writes=%d results=%d", out, args.Load(), writes, results.Load())
			}
			if phase == "output" {
				if !out.OutputBlocked || streamed.Len() != 0 || strings.Contains(out.Content, "part") {
					t.Fatalf("blocked output released: %+v", out)
				}
			} else if streamed.String() != "part\ntwo" || out.Content != streamed.String() {
				t.Fatalf("bad reply: %+v", out)
			}
		})
	}
}
