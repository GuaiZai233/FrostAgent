package llm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func scheduledCall(id, name string) core.ToolCall {
	return core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: "{}"}}
}

func TestScheduledAgentIsolatesContextAndReportsUsage(t *testing.T) {
	var rounds, queries int
	lookup := ScheduledAgentTool{
		Definition: core.Tool{Name: "weather"},
		Call: func(context.Context, string) (string, error) {
			queries++
			return "rain", nil
		},
	}
	engine := &Engine{ModelName: "test-model", Provider: injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		rounds++
		if len(req.Tools) != 2 || !slices.Equal([]string{req.Tools[0].Name, req.Tools[1].Name}, []string{StaySilentToolName, "weather"}) {
			t.Fatalf("unexpected tool definitions: %+v", req.Tools)
		}
		if req.UsageModule != "dialogue" || !req.BoundedOutput || req.Model != "test-model" {
			t.Fatalf("incorrect scheduled model request: %+v", req)
		}
		switch rounds {
		case 1:
			if len(req.Messages) != 2 || !strings.Contains(req.Messages[1].Content.(string), "check weather") {
				t.Fatalf("initial transcript: %+v", req.Messages)
			}
			return &core.ChatResponse{Message: core.ChatMessage{ToolCalls: []core.ToolCall{scheduledCall("a", "weather")}}, Usage: &core.Usage{TotalTokens: 17}}, nil
		case 2:
			if len(req.Messages) != 4 || req.Messages[3].Role != "tool" || req.Messages[3].Content != "rain" {
				t.Fatalf("query transcript: %+v", req.Messages)
			}
			return &core.ChatResponse{Message: core.ChatMessage{Content: "Bring an umbrella."}, Usage: &core.Usage{PromptTokens: 3, CompletionTokens: 2}}, nil
		default:
			t.Fatal("unexpected additional model call")
			return nil, nil
		}
	})}
	result, err := engine.RunScheduledAgent(t.Context(), ScheduledAgentInput{Instruction: "check weather", Tools: []ScheduledAgentTool{lookup}})
	if err != nil || result.Output != "Bring an umbrella." || result.Silent || result.Usage != 22 || queries != 1 {
		t.Fatalf("result %+v, queries %d, err %v", result, queries, err)
	}
}

func TestScheduledAgentCarriesConnectorWarningToNextRequest(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return &core.ChatResponse{Message: core.ChatMessage{ToolCalls: []core.ToolCall{scheduledCall("a", "weather")}}}, nil
		}
		return textResponse("forecast summary"), nil
	}}
	engine := &Engine{Provider: provider}
	aggressiveSecurity(engine, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult {
			return security.ClassificationResult{Category: security.RiskCategoryPromptInjection, RiskLevel: security.RiskLevelMedium}, nil
		}
		return passResult()
	})
	_, err := engine.RunScheduledAgent(t.Context(), ScheduledAgentInput{TaskID: "synthetic-task", Preview: true,
		Tools: []ScheduledAgentTool{{Definition: core.Tool{Name: "weather"}, Call: func(context.Context, string) (string, error) {
			return "fixture result", nil
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	messages := provider.requestAt(1).Messages
	if len(messages) != 5 || messages[1].Role != core.RoleSystem || messageText(messages[1].Content) != security.MediumRiskWarningNotice {
		t.Fatalf("expected a trusted warning in the connector continuation: %+v", messages)
	}
}

func TestScheduledAgentWatchdogIsolatesRestoredTask(t *testing.T) {
	var principal security.Principal
	provider := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("fixture"), nil
	})
	source := &Engine{InstanceID: "fixture-source", Provider: provider}
	aggressiveSecurity(source, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		principal = input.Principal
		return passResult()
	})
	restored := &Engine{InstanceID: "fixture-restored", Provider: provider, Security: source.Security}
	input := ScheduledAgentInput{TaskID: "shared-restored-task", Instruction: "fixture input"}
	if _, err := restored.RunScheduledAgent(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	if err := source.Security.Access.Lock(principal, "fixture lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.RunScheduledAgent(t.Context(), input); err == nil {
		t.Fatal("locked restored task reached model")
	}
	if result, err := source.RunScheduledAgent(t.Context(), input); err != nil || result.Output != "fixture" {
		t.Fatalf("restored task lock affected the source: %+v %v", result, err)
	}
}

func TestScheduledAgentRejectsUnsafeBatchesAndQueryFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		calls      []core.ToolCall
		failure    error
		wantCalls  int
		wantSilent bool
	}{
		{name: "undeclared send", calls: []core.ToolCall{scheduledCall("a", "query"), scheduledCall("b", "send_message")}},
		{name: "mixed silence", calls: []core.ToolCall{scheduledCall("a", "query"), scheduledCall("b", StaySilentToolName)}},
		{name: "query failure", calls: []core.ToolCall{scheduledCall("a", "query")}, failure: errors.New("query failed"), wantCalls: 1},
		{name: "explicit silence", calls: []core.ToolCall{scheduledCall("a", StaySilentToolName)}, wantSilent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries int
			engine := &Engine{Provider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				return &core.ChatResponse{Message: core.ChatMessage{ToolCalls: tc.calls}}, nil
			})}
			result, err := engine.RunScheduledAgent(t.Context(), ScheduledAgentInput{Tools: []ScheduledAgentTool{{
				Definition: core.Tool{Name: "query"},
				Call: func(context.Context, string) (string, error) {
					queries++
					return "", tc.failure
				},
			}}})
			if (err == nil) != tc.wantSilent || result.Silent != tc.wantSilent || result.Output != "" || queries != tc.wantCalls {
				t.Fatalf("result %+v, queries %d, err %v", result, queries, err)
			}
		})
	}
}
