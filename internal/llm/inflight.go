package llm

import (
	"context"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// executeToolRecovered turns a tool panic into an error. The panic would
// otherwise crash the process from the worker goroutine.
func executeToolRecovered(ctx context.Context, tool ToolExecutor, call ToolCall) (result core.ToolExecutionResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = core.ToolExecutionResult{}, fmt.Errorf("tool panic: %v", recovered)
		}
	}()
	return executeToolResult(ctx, tool, call)
}

// Fill every unfinished call in a partial batch. Unknown side effects are not
// replayable successes or failures; the model must check their status first.
func completeInterruptedTranscript(messages []ChatMessage, started map[string]bool) []ChatMessage {
	result := cloneMessages(messages)
	last := -1
	for i := len(result) - 1; i >= 0; i-- {
		if result[i].Role == "assistant" && len(result[i].ToolCalls) > 0 {
			last = i
			break
		}
		if result[i].Role != "tool" {
			break
		}
	}
	if last < 0 {
		return result
	}
	completed := make(map[string]bool)
	for _, msg := range result[last+1:] {
		completed[msg.ToolCallID] = true
	}
	for _, call := range result[last].ToolCalls {
		if completed[call.ID] {
			continue
		}
		content := "Interrupted before execution: this tool was not started."
		if started[call.ID] {
			content = "Interrupted while executing: outcome unknown. Side effects may already have occurred. Do not repeat this operation automatically; verify its status first."
		}
		result = append(result, ChatMessage{Role: "tool", ToolCallID: call.ID, Content: content})
	}
	return result
}

func (e *Engine) executeInterruptibleTool(ctx context.Context, tool ToolExecutor, call ToolCall) (core.ToolExecutionResult, error) {
	if runCanceled(ctx) {
		return core.ToolExecutionResult{}, context.Canceled
	}
	type response struct {
		result core.ToolExecutionResult
		err    error
	}
	worker, leave, ok := e.enterAgent(ctx)
	if !ok {
		return core.ToolExecutionResult{}, context.Canceled
	}
	done := make(chan response, 1)
	run, _ := RunContextFromContext(ctx)
	sandboxUse := e.reserveRunSandbox(run)
	go func() {
		// An interrupted turn may stop waiting while the tool still uses the sandbox.
		defer leave()
		defer sandboxUse.Done()
		if !sandboxUse.Wait(worker) || runCanceled(worker) {
			done <- response{err: context.Canceled}
			return
		}
		result, err := executeToolRecovered(worker, tool, call)
		done <- response{result, err}
	}()
	select {
	case value := <-done:
		return value.result, value.err
	case <-ctx.Done():
		return core.ToolExecutionResult{}, ctx.Err()
	}
}

// Transport admission is checked by the adapter immediately before the write.
// An admitted operation may finish in the background; its callback must record
// confirmed side effects independently of the cancelled attempt's local state.
func awaitDelivery(ctx context.Context, operation func() error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		if ctx.Err() != nil {
			done <- ctx.Err()
			return
		}
		done <- operation()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *SessionTurn) AwaitDelivery(operation func()) {
	if t == nil {
		operation()
		return
	}
	_ = awaitDelivery(t.Context(), func() error { operation(); return nil })
}
