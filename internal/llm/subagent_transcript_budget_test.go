package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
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
	baseTokens, err := billing.EstimateTranscriptTokens(req.Messages, req.Tools)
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
	if tokens, err := billing.EstimateTranscriptTokens(req.Messages, req.Tools); err != nil || tokens != MaxContextTokens {
		t.Fatalf("request estimate = %d, err = %v; want %d", tokens, err, MaxContextTokens)
	}

	overLimit, err := engine.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: taskAtLimit + "!"})
	if err != nil || overLimit.Status != SubagentStatusPartial || overLimit.Iterations != 0 || provider.calls() != 2 {
		t.Fatalf("over limit = %+v, err = %v, calls = %d", overLimit, err, provider.calls())
	}
}

func TestRunSubagentTranscriptBudgetCountsProviderReplay(t *testing.T) {
	const progress = "fixture-progress"
	chatReply := func(firstText, secondText, id, reasoning string) string {
		return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":%q},{"type":"text","text":%q}],"reasoning_content":%q,"tool_calls":[{"id":%q,"type":"function","function":{"name":"execute_command","arguments":"{\"command\":\"fixture\"}"}}]}}]}`, progress+firstText, secondText, reasoning, id)
	}
	responsesReply := func(text, encrypted, summary string) string {
		return fmt.Sprintf(`{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":%q}],"encrypted_content":%q},{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]},{"type":"function_call","call_id":"fixture-call","name":"execute_command","arguments":"{\"command\":\"fixture\"}"}]}`, summary, "fixture-replayed-reasoning"+encrypted, progress+text)
	}
	punctuation := strings.Repeat("!", 24_000)
	// Separately these contribute 20k and 24k tokens. Applying the heuristic
	// to the entire array would estimate only about 26k, below the 40k margin.
	longWord := strings.Repeat("x", 80_000)
	chatFinal := `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`
	responsesFinal := `{"output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}`

	for _, tc := range []struct {
		name       string
		format     api.Format
		first      string
		final      string
		overBudget bool
	}{
		{"multipart fits", api.ChatCompletions, chatReply("", punctuation, "fixture-call", ""), chatFinal, false},
		{"multipart over budget", api.ChatCompletions, chatReply("", strings.Repeat("!", 45_000), "fixture-call", ""), chatFinal, true},
		{"multipart mixed parts over budget", api.ChatCompletions, chatReply(longWord, punctuation, "fixture-call", ""), chatFinal, true},
		{"multipart with reasoning over budget", api.ChatCompletions, chatReply("", punctuation, "fixture-call", strings.Repeat("!", 20_000)), chatFinal, true},
		{"native replay fits", api.Responses, responsesReply(punctuation, "", ""), responsesFinal, false},
		{"native replay over budget", api.Responses, responsesReply(punctuation, strings.Repeat("!", 20_000), ""), responsesFinal, true},
		{"native replay mixed items over budget", api.Responses, responsesReply(punctuation, longWord, ""), responsesFinal, true},
		{"native replay mixed fields over budget", api.Responses, responsesReply("", longWord, punctuation), responsesFinal, true},
		// The ID fits in the remaining budget once, but occurs on both sides of the call/result pair.
		{"call and result IDs over budget", api.ChatCompletions, chatReply("", "", "fixture-call"+strings.Repeat("!", 22_000), ""), chatFinal, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					fmt.Fprint(w, tc.first)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				for _, want := range []string{progress, "fixture-call", "stdout"} {
					if !strings.Contains(string(body), want) {
						t.Errorf("continuation missing %q", want)
					}
				}
				if tc.format == api.Responses && !strings.Contains(string(body), "fixture-replayed-reasoning") {
					t.Error("same-route continuation did not replay native state")
				}
				fmt.Fprint(w, tc.final)
			}))
			defer server.Close()
			engine, _ := newSubagentTestEngine(api.NewClient(server.URL, "", tc.format, 0), &recordingSandbox{})
			task := SubagentTask{Task: "Collect output." + strings.Repeat("!", MaxContextTokens-40_000)}
			report, err := engine.RunSubagent(subagentCtx("session", "actor"), subagent.Coder, task)
			if err != nil || len(report.Steps) != 1 || !report.Steps[0].OK {
				t.Fatalf("status = %s, steps = %+v, err = %v; want one successful tool step", report.Status, report.Steps, err)
			}
			if tc.overBudget {
				if report.Status != SubagentStatusPartial || calls.Load() != 1 || report.Iterations != 1 || !report.Resumable {
					t.Fatalf("status = %s, calls = %d, iterations = %d, resumable = %t; want a partial after one call", report.Status, calls.Load(), report.Iterations, report.Resumable)
				}
				if !strings.Contains(report.Report, "上下文 token 预算") || !strings.Contains(report.Report, progress) {
					t.Error("partial report missing the budget explanation or earlier progress")
				}
			} else if report.Status != SubagentStatusOK || report.Report != "done" || calls.Load() != 2 {
				t.Fatalf("status = %s, calls = %d; want final report after two calls", report.Status, calls.Load())
			}
		})
	}
}

func TestRunSubagentTranscriptBudgetStopsWhenEstimateUnavailable(t *testing.T) {
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, _ int, _ core.ChatRequest) (*core.ChatResponse, error) {
		resp := toolCallResponse("fixture-call", subagent.ToolExecuteCommand, `{"command":"fixture"}`)
		resp.Message.Content = map[string]any{"unexpected": "fixture"}
		return resp, nil
	}}
	engine, _ := newSubagentTestEngine(provider, &recordingSandbox{})
	report, err := engine.RunSubagent(subagentCtx("session", "actor"), subagent.Coder, SubagentTask{Task: "Collect output."})
	if err != nil || report.Status != SubagentStatusPartial || provider.calls() != 1 || report.Iterations != 1 || !report.Resumable {
		t.Fatalf("status = %s, calls = %d, iterations = %d, resumable = %t, err = %v; want a partial after one call", report.Status, provider.calls(), report.Iterations, report.Resumable, err)
	}
}
