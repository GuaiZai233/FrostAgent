package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestToolBindingPreservesProviderAndExecutorContracts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	call := ToolCall{ID: "fixture", Type: "function", Function: ToolCallFunction{Name: "sample", Arguments: `{"n":9007199254740993}`}}
	want := ToolExecutionResult{Content: "visible", MemoryWritten: true, MessagePayload: "pending", PlatformActionPayload: "action", HistoryRestricted: true, RawResult: "original", HistoryRefID: "ref"}
	failure := errors.New("fixture failure")
	binding := ToolBinding{
		Definition: Tool{Name: "sample", Description: "fixture", Parameters: map[string]any{"type": "object"}},
		Execute: func(received context.Context, input ToolCall) (ToolExecutionResult, error) {
			if received != ctx || input != call {
				t.Fatal("lost host context or changed invocation")
			}
			return want, failure
		},
	}
	req := ChatRequest{Tools: []Tool{binding.Definition}}
	if _, err := json.Marshal(req.Tools); err != nil {
		t.Fatal(err)
	}
	got, err := binding.Execute(ctx, call)
	if got != want || !errors.Is(err, failure) {
		t.Fatalf("result = %+v, error = %v", got, err)
	}
}
