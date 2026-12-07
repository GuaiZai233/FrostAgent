package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestRunSubagentTranscriptBudgetPreservesProgress(t *testing.T) {
	const progress = "Collected the first tool result."
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		switch call {
		case 0:
			resp := toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"first"}`)
			resp.Message.Content = progress
			return resp, nil
		case 1:
			return toolCallResponse("c2", subagent.ToolExecuteCommand, `{"command":"second"}`), nil
		default:
			return textResponse("unexpected third call"), nil
		}
	}}
	engine, command := newSubagentTestEngine(provider, &recordingSandbox{})
	command.output = `{"stdout":"` + strings.Repeat("!", MaxContextTokens/2) + `","exit_code":0}`
	// Each result fits the tool output cap, but the two together exhaust
	// the request budget once the rest of the transcript is included.
	if len(command.output) > MaxToolOutputBytes {
		t.Fatal("fixture exceeds the tool output cap")
	}

	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "collect output"})
	if err != nil || report.Status != SubagentStatusPartial || !report.Resumable {
		t.Fatalf("report = %+v, err = %v; want a partial report with a checkpoint", report, err)
	}
	if provider.calls() != 2 || report.Iterations != 2 || len(report.Steps) != 2 {
		t.Fatalf("calls = %d, iterations = %d, steps = %d; want two each", provider.calls(), report.Iterations, len(report.Steps))
	}
	for _, want := range []string{"上下文 token 预算", "resume_run_id", progress} {
		if !strings.Contains(report.Report, want) {
			t.Errorf("report %q missing %q", report.Report, want)
		}
	}
}

func TestRunSubagentTranscriptBudgetCountsOutgoingRequest(t *testing.T) {
	const notice = "Fixture security notice."
	const taskText = "check"
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "s1", ActorUserID: "u1", SecurityNotice: notice})
	probe, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: taskText})
	if err != nil || probe.Status != SubagentStatusOK || provider.calls() != 1 {
		t.Fatalf("probe = %+v, err = %v, calls = %d", probe, err, provider.calls())
	}
	req := provider.requestAt(0)
	if !transcriptContains(req.Messages, notice) || len(req.Tools) == 0 {
		t.Fatal("fixture request must contain the security notice and tools")
	}
	baseTokens, err := billing.EstimateMessagesTokens(req.Messages, req.Tools)
	if err != nil || baseTokens >= MaxContextTokens {
		t.Fatalf("fixture estimate = %d, err = %v", baseTokens, err)
	}

	// Each exclamation mark contributes one estimated token. With one extra,
	// omitting either the security notice or tools would keep the request under
	// budget and wrongly allow the next dispatch.
	taskAtLimit := taskText + strings.Repeat("!", MaxContextTokens-baseTokens)
	atLimit, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: taskAtLimit})
	if err != nil || atLimit.Status != SubagentStatusOK || atLimit.Report != "done" || provider.calls() != 2 {
		t.Fatalf("at limit = %+v, err = %v, calls = %d", atLimit, err, provider.calls())
	}
	req = provider.requestAt(1)
	if tokens, err := billing.EstimateMessagesTokens(req.Messages, req.Tools); err != nil || tokens != MaxContextTokens {
		t.Fatalf("request estimate = %d, err = %v; want %d", tokens, err, MaxContextTokens)
	}

	overLimit, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: taskAtLimit + "!"})
	if err != nil || overLimit.Status != SubagentStatusPartial || overLimit.Iterations != 0 || provider.calls() != 2 {
		t.Fatalf("over limit = %+v, err = %v, calls = %d", overLimit, err, provider.calls())
	}
}
