package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestRunSubagentForcedFinalKeepsOnlyReviewedText(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, req core.ChatRequest) (*core.ChatResponse, error) {
		if req.ToolChoice == "none" {
			// A provider that ignores tool_choice still emits a call.
			resp := toolCallResponse("late", subagent.ToolExecuteCommand, `{"command":"SECRETARGS"}`)
			resp.Message.Content = "进展汇报"
			return resp, nil
		}
		return toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"true"}`), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentMaxIterations = 2
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusPartial || report.Report != "进展汇报" {
		t.Fatalf("report = %+v err = %v", report, err)
	}
	saved := savedTranscript(t, engine)
	last := saved[len(saved)-1]
	if last.Role != core.RoleAssistant || len(last.ToolCalls) != 0 || messageText(last.Content) != "进展汇报" {
		t.Fatalf("checkpoint ends with %+v", last)
	}
	for _, msg := range saved {
		for _, call := range msg.ToolCalls {
			if strings.Contains(call.Function.Arguments, "SECRETARGS") {
				t.Fatal("skipped, unreviewed tool arguments were checkpointed")
			}
		}
	}
}

func TestRunSubagentEmptyFinalAnswerIsNotSuccess(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			resp := toolCallResponse("c1", subagent.ToolExecuteCommand, `{"command":"go test ./..."}`)
			resp.Message.Content = "准备运行测试"
			return resp, nil
		}
		return textResponse(""), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusPartial || !strings.Contains(report.Report, "没有给出最终汇报") {
		t.Fatalf("earlier narration reported as success: %+v err = %v", report, err)
	}
}

func TestRunSubagentRejectedReportIsFailed(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("INJECTED report"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	blockInjectedResults(engine, t)
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.Status != SubagentStatusFailed || strings.Contains(report.Report, "INJECTED") {
		t.Fatalf("report = %+v err = %v", report, err)
	}
}

func TestRunSubagentResumeRestoresWarnings(t *testing.T) {
	tool := newToggleTool(subagent.ToolReadFile)
	tool.run = func(context.Context) (string, error) { return "MARK result", nil }
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, call int, _ core.ChatRequest) (*core.ChatResponse, error) {
		if call == 0 {
			return toolCallResponse("c1", subagent.ToolReadFile, `{"path":"/sandbox/a"}`), nil
		}
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	engine.SubagentTools[subagent.ToolReadFile] = tool
	aggressiveSecurity(engine, t, func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult && strings.Contains(input.Content, "MARK") {
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelMedium}, nil
		}
		return passResult()
	})
	first, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || !first.Resumable {
		t.Fatalf("first = %+v err = %v", first, err)
	}
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: first.RunID}); err != nil {
		t.Fatal(err)
	}
	resumed := provider.requestAt(2).Messages
	if len(resumed) < 2 || resumed[1].Role != core.RoleSystem || !strings.Contains(messageText(resumed[1].Content), security.MediumRiskWarningNotice) {
		t.Fatalf("resumed request lost the warning: %+v", resumed[:min(2, len(resumed))])
	}
}

func TestRunSubagentLatestWaitsForActiveRun(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("done"), nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	if _, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "older"}); err != nil {
		t.Fatal(err)
	}
	// Another run of the same agent is still finishing.
	release := engine.subagentRuns.begin(subagentRunKey{session: "s1", owner: "u1", agent: subagent.Coder.Name, epoch: engine.sessionEpoch("s1")})
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: SubagentResumeLatest})
	if err != nil || report.Status != SubagentStatusFailed || !strings.Contains(report.Report, "正在收尾") {
		t.Fatalf("latest picked a run while another was active: %+v err = %v", report, err)
	}
	release()
	report, err = engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "继续", ResumeRunID: SubagentResumeLatest})
	if err != nil || report.Status != SubagentStatusOK {
		t.Fatalf("latest after release: %+v err = %v", report, err)
	}
}

func TestRunSubagentTruncatedTextOnlyReportIsPartial(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse(strings.Repeat("代码", SubagentReportLimit)), nil
	}}
	engine, _ := newSubagentTestEngine(provider, nil)
	engine.SandboxBackend = nil
	report, err := engine.RunSubagent(subagentCtx("s1", "u1"), subagent.Coder, SubagentTask{Task: "x"})
	if err != nil || report.WorkDir != "" || report.Status != SubagentStatusPartial || !strings.Contains(report.Report, "resume_run_id") {
		t.Fatalf("report status = %s workdir = %q tail = %q err = %v", report.Status, report.WorkDir, report.Report[max(0, len(report.Report)-200):], err)
	}
}
