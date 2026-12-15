package llm

import (
	"context"
	"errors"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"strings"
	"testing"
)

type structuredResultTool struct {
	staticTool
	output core.ToolExecutionResult
	err    error
}

func (t *structuredResultTool) ExecuteResult(context.Context, string) (core.ToolExecutionResult, error) {
	return t.output, t.err
}

func runResultTool(t *testing.T, tool ToolExecutor, hook func(string) error, controllers ...*security.Controller) AgentRunResult {
	t.Helper()
	engine := &Engine{
		MaxIterations: 3,
		ToolRegistry:  map[string]ToolExecutor{tool.Name(): tool},
		Provider: &sequentialProvider{responses: []core.ChatResponse{{Message: core.ChatMessage{
			Role: core.RoleAssistant,
			ToolCalls: []core.ToolCall{{ID: "call_test", Type: "function", Function: core.ToolCallFunction{
				Name: tool.Name(), Arguments: `{"action":"write","content":"test memory"}`,
			}}},
		}}}},
	}
	if len(controllers) > 0 {
		engine.Security = controllers[0]
	}
	return engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, RunContext{SendHook: hook, ActorPlatform: "test-platform", ActorUserID: "test_actor"})
}

func TestStructuredMemoryEffectDoesNotDependOnResultWording(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		written bool
		err     error
		want    bool
	}{
		{"changed wording", "persisted with different wording", true, nil, true},
		{"text alone", "记忆已写入", false, nil, false},
		{"failed execution", "failed", true, errors.New("test failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &structuredResultTool{staticTool: staticTool{name: "memory", result: "legacy method must not determine the result"}, output: core.ToolExecutionResult{Content: tc.content, MemoryWritten: tc.written}, err: tc.err}
			if result := runResultTool(t, tool, nil); result.MemoryWritten != tc.want {
				t.Fatalf("MemoryWritten = %t, want %t", result.MemoryWritten, tc.want)
			}
		})
	}
}

func TestStructuredMessageDeliveryUsesExplicitPayload(t *testing.T) {
	payload := `{"messages":[{"type":"plain","text":"test delivery"}]}`
	for _, tc := range []struct {
		name   string
		output core.ToolExecutionResult
		err    error
		want   int
	}{
		{"explicit payload", core.ToolExecutionResult{Content: "prepared", MessagePayload: payload}, nil, 1},
		{"JSON text is not a delivery", core.ToolExecutionResult{Content: payload}, nil, 0},
		{"failed execution", core.ToolExecutionResult{Content: "failed", MessagePayload: payload}, errors.New("test failure"), 0},
		{"oversize payload", core.ToolExecutionResult{Content: "oversize", MessagePayload: strings.Repeat("x", MaxToolOutputBytes+1)}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tool := &structuredResultTool{staticTool: staticTool{name: "send_message"}, output: tc.output, err: tc.err}
			runResultTool(t, tool, func(got string) error {
				calls++
				if got != payload {
					t.Errorf("delivered content instead of structured payload: %q", got)
				}
				return nil
			})
			if calls != tc.want {
				t.Fatalf("delivery calls = %d, want %d", calls, tc.want)
			}
		})
	}
}

func TestLegacyMemoryAndMessageResultsRemainCompatible(t *testing.T) {
	if result := runResultTool(t, &staticTool{name: "memory", result: "记忆已写入"}, nil); !result.MemoryWritten {
		t.Fatal("legacy memory execution lost its compatibility path")
	}
	calls := 0
	runResultTool(t, &staticTool{name: "send_message", result: `{"messages":[{"type":"plain","text":"legacy"}]}`}, func(string) error { calls++; return nil })
	if calls != 1 {
		t.Fatal("legacy message execution lost its compatibility path")
	}
}

func TestStructuredPayloadIsInspectedAndFilteredBeforeDelivery(t *testing.T) {
	controller := security.NewController(t.TempDir())
	controller.SetMode(security.ControlModeAggressive)
	inspected := false
	controller.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult && strings.Contains(input.Content, "test-payload-marker") {
			inspected = true
			return security.ClassificationResult{Category: security.RiskCategoryDataExfiltration, RiskLevel: security.RiskLevelHigh}, nil
		}
		return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
	}})
	tool := &structuredResultTool{staticTool: staticTool{name: "send_message"}, output: core.ToolExecutionResult{
		Content:        "prepared",
		MessagePayload: `{"messages":[{"type":"plain","text":"test-payload-marker"}]}`,
	}}
	calls := 0
	runResultTool(t, tool, func(string) error { calls++; return nil }, controller)
	if !inspected || calls != 0 {
		t.Fatalf("payload security gate was bypassed: inspected=%t, deliveries=%d", inspected, calls)
	}
}

func TestQQPlatformActionsPassSecurityAndRunGates(t *testing.T) {
	payload := `{"action":"send","arguments":{"messages":[{"type":"plain","text":"qq-payload-marker"}]}}`
	for _, tc := range []struct {
		name                                       string
		block, proactive, mock, oversize, canceled bool
		want                                       int
	}{
		{name: "allowed", want: 1}, {name: "security rejection", block: true}, {name: "proactive", proactive: true}, {name: "mock", mock: true}, {name: "oversize", oversize: true}, {name: "canceled", canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := core.ToolExecutionResult{Content: "prepared", PlatformActionPayload: payload}
			if tc.oversize {
				output.PlatformActionPayload = strings.Repeat("x", MaxToolOutputBytes+1)
			}
			tool := &structuredResultTool{staticTool: staticTool{name: "qq_extend_messages"}, output: output}
			engine := &Engine{MaxIterations: 3, ToolRegistry: map[string]ToolExecutor{"qq_extend_messages": tool}, Provider: &sequentialProvider{responses: []core.ChatResponse{{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "qq-fixture", Type: "function", Function: core.ToolCallFunction{Name: "qq_extend_messages", Arguments: `{}`}}}}}}}}
			inspected := false
			if tc.block {
				controller := security.NewController(t.TempDir())
				controller.SetMode(security.ControlModeAggressive)
				controller.Watchdog.SetClassifier(&mockGateClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
					if input.Stage == security.StageToolResult && strings.Contains(input.Content, "qq-payload-marker") {
						inspected = true
						return security.ClassificationResult{Category: security.RiskCategoryDataExfiltration, RiskLevel: security.RiskLevelHigh}, nil
					}
					return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone}, nil
				}})
				engine.Security = controller
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			calls := 0
			engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture"}}, RunContext{Context: ctx, ActorPlatform: "fixture", ActorUserID: "fixture-actor", Proactive: tc.proactive, Mock: tc.mock, PlatformActionHook: func(_ context.Context, got string) (core.PlatformActionResult, error) {
				calls++
				if got != payload {
					t.Error("platform payload changed")
				}
				return core.PlatformActionResult{Content: `{"ok":true}`, MessagesSent: 1}, nil
			}})
			if calls != tc.want || tc.block && !inspected {
				t.Fatalf("calls=%d want=%d inspected=%t", calls, tc.want, inspected)
			}
		})
	}
}

func TestQQExternalDeliveryDoesNotMarkSourceReply(t *testing.T) {
	for _, external := range []int{0, 1} {
		ctx := WithRunContext(context.Background(), RunContext{PlatformActionHook: func(context.Context, string) (core.PlatformActionResult, error) {
			return core.PlatformActionResult{Content: "confirmed", MessagesSent: 1, ExternalMessagesSent: external}, nil
		}})
		engine := &Engine{}
		content, sourceReply, _ := dialogueServices{engine: engine}.deliverToolResult(ctx, "send_rich_image", core.ToolExecutionResult{PlatformActionPayload: `{}`}, "prepared")
		if content != "confirmed" || sourceReply != (external == 0) {
			t.Fatalf("external=%d content=%s sourceReply=%t", external, content, sourceReply)
		}
	}
}
