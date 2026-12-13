package llm

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

type gateTool struct{ *proactiveMessageTool }

func (gateTool) Parameters() map[string]any { return map[string]any{"type": "object"} }

// Exercise the same installed tool and trusted archive scope through the public
// entry point. Temporary runs waive the archive, not an earlier admission gate.
func TestDialogueExecutionGates(t *testing.T) {
	for _, tc := range []struct {
		name                                                              string
		temporary, rejectCommit, truncated, forbiddenSibling, archiveDown bool
		wantRounds, wantCalls, wantRows                                   int
	}{
		{name: "ordinary", wantRounds: 2, wantCalls: 1, wantRows: 1},
		{name: "archive unavailable", archiveDown: true, wantRounds: 1},
		{name: "temporary", temporary: true, wantRounds: 2, wantCalls: 1},
		{name: "temporary settlement failure", temporary: true, rejectCommit: true, wantRounds: 1},
		{name: "temporary truncated", temporary: true, truncated: true, wantRounds: 2},
		{name: "temporary proactive preflight", temporary: true, forbiddenSibling: true, wantRounds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var commits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				reservation := billing.LLMReservationResult{ReservationID: "fixture-reservation", Decision: billing.DecisionReserved, Status: billing.StatusReserved}
				switch r.URL.Path {
				case "/v1/billing/llm/reservations":
				case "/v1/billing/llm/reservations/fixture-reservation/commit":
					commits.Add(1)
					if tc.rejectCommit {
						http.Error(w, "fixture settlement rejected", http.StatusBadRequest)
						return
					}
					reservation.Status = billing.StatusCommitted
				default:
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": reservation})
			}))
			defer server.Close()
			e, ctx, db := historyEngine(t)
			if tc.archiveDown {
				if _, err := db.SQL.Exec(`DROP TABLE tool_history`); err != nil {
					t.Fatal(err)
				}
			}
			e.ModelName, e.MaxIterations = "fixture-model", 2
			e.BillingClient = billing.NewClient(server.URL, "test-token", time.Second)
			e.BillingConfig = billing.Config{Enabled: true, Timeout: time.Second, MaxOutputTokens: 1024, SafetyMultiplier: 1.2}
			tool := &proactiveMessageTool{structuredResultTool: structuredResultTool{staticTool: staticTool{name: "fixture_read"}, output: core.ToolExecutionResult{Content: "fixture data"}}}
			if err := e.InstallTools([]ToolExecutor{gateTool{tool}}, nil); err != nil {
				t.Fatal(err)
			}
			calls := []core.ToolCall{{ID: "read", Type: "function", Function: core.ToolCallFunction{Name: tool.Name(), Arguments: `{}`}}}
			if tc.forbiddenSibling {
				calls = append(calls, core.ToolCall{ID: "forbidden", Type: "function", Function: core.ToolCallFunction{Name: "ban_user", Arguments: `{}`}})
			}
			usage := &core.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7}
			provider := &scriptedLLMProvider{responses: []*core.ChatResponse{
				{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: calls}, Usage: usage, OutputTruncated: tc.truncated},
				{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "finished"}, Usage: usage},
			}}
			e.Provider = provider
			run := mustRun(ctx)
			run.Billing = &BillingRunState{Platform: "fixture", ExternalID: "fixture-actor", TaskID: "fixture-task", BillingActive: true}
			run.Proactive = tc.forbiddenSibling
			if tc.temporary {
				run.TempChat = &TempChat{}
			}
			events := observeDialogue(t, e)
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture input"}}, run)
			events.check(t, tc.wantCalls, 0, result.Error != nil)
			if provider.rounds != tc.wantRounds || int(commits.Load()) != tc.wantRounds || tool.calls != tc.wantCalls || result.Usage.TotalTokens != 7*tc.wantRounds {
				t.Fatalf("rounds=%d commits=%d executions=%d result=%+v", provider.rounds, commits.Load(), tool.calls, result)
			}
			if len(provider.reqTools[0]) != 1 || provider.reqTools[0][0].Name != tool.Name() {
				t.Fatalf("allowed tool not advertised: %+v", provider.reqTools[0])
			}
			switch {
			case tc.archiveDown:
				if !errors.Is(result.Error, errToolHistoryStorage) {
					t.Fatalf("archive gate: %+v", result)
				}
				return
			case tc.rejectCommit:
				if result.Error == nil || !strings.Contains(result.Content, "计费结算失败") {
					t.Fatalf("settlement gate: %+v", result)
				}
			case tc.forbiddenSibling:
				if !result.Silent || result.Error != nil || result.Content != "" {
					t.Fatalf("batch gate: %+v", result)
				}
			default:
				if result.Error != nil || result.Content != "finished" {
					t.Fatalf("completion: %+v", result)
				}
			}
			rows, err := e.ToolHistory.Export(ctx)
			if err != nil || len(rows) != tc.wantRows || (len(rows) > 0 && rows[0].State != "complete") {
				t.Fatalf("archive=%+v err=%v", rows, err)
			}
		})
	}
}

func TestAwarenessRejectedBatchRetainsConfirmedReply(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	const payload = `{"messages":[{"type":"plain","text":"confirmed"}]}`
	send := &proactiveMessageTool{structuredResultTool: structuredResultTool{staticTool: staticTool{name: "send_message"}, output: core.ToolExecutionResult{MessagePayload: payload}}}
	read := &proactiveMessageTool{structuredResultTool: structuredResultTool{staticTool: staticTool{name: "fixture_read"}}}
	if err := e.InstallTools([]ToolExecutor{gateTool{send}, gateTool{read}}, nil); err != nil {
		t.Fatal(err)
	}
	provider := &scriptedLLMProvider{responses: []*core.ChatResponse{
		{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "reply", Type: "function", Function: core.ToolCallFunction{Name: send.Name(), Arguments: payload}}}}},
		{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{
			{ID: "read", Type: "function", Function: core.ToolCallFunction{Name: read.Name(), Arguments: `{}`}},
			{ID: "forbidden", Type: "function", Function: core.ToolCallFunction{Name: "ban_user", Arguments: `{}`}},
		}}},
	}}
	e.Provider, e.MaxIterations = provider, 3
	run := mustRun(ctx)
	run.Proactive, run.Awareness = true, true
	var sends atomic.Int32
	run.SendHook = func(string) error { sends.Add(1); return nil }
	result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture input"}}, run)
	rows, err := e.ToolHistory.Export(ctx)
	if result.Error != nil || result.Silent || result.Content != "" || provider.rounds != 2 || sends.Load() != 1 || send.calls != 1 || read.calls != 0 || err != nil || len(rows) != 1 || rows[0].Tool != send.Name() || rows[0].State != "complete" {
		t.Fatalf("result=%+v rounds=%d sends=%d executions=%d/%d rows=%+v err=%v", result, provider.rounds, sends.Load(), send.calls, read.calls, rows, err)
	}
}

// Terminal control must not lose earlier usage, durable writes or the private
// call/result pairs. None of the internal checkpoint is public session history.
func TestDialogueTerminalFinalization(t *testing.T) {
	for _, name := range []string{StaySilentToolName, security.BanUserToolName, "exhaust"} {
		t.Run(name, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			e.SessionManager = NewSessionManager()
			e.MaxIterations = 2
			session := e.SessionManager.GetOrCreate("fixture-session")
			turn := session.ReserveSequenceTurn("fixture-lane", true, false)
			turn.Wait()
			defer turn.Done()
			run := mustRun(ctx)
			run.SessionID, run.Turn, run.Epoch = session.ID(), turn, turn.Epoch()
			write := &structuredResultTool{staticTool: staticTool{name: "memory"}, output: core.ToolExecutionResult{Content: "written", MemoryWritten: true}}
			terminal := &structuredResultTool{staticTool: staticTool{name: name}, output: core.ToolExecutionResult{Content: "ok"}}
			if name == security.BanUserToolName {
				terminal.err = security.ErrBanUserSuccess
			}
			e.ToolRegistry = map[string]ToolExecutor{write.Name(): write, name: terminal}
			first, last := injectionCalls(write.Name()), injectionCalls(name)
			first.Usage = &core.Usage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5}
			last.Usage = &core.Usage{PromptTokens: 6, CompletionTokens: 2, TotalTokens: 8}
			e.Provider = &scriptedLLMProvider{responses: []*core.ChatResponse{first, last}}
			events := observeDialogue(t, e)
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture"}}, run)
			events.check(t, 2, 0, false)
			if result.Error != nil || result.LLMFailed || result.FinalMessage != nil || !result.MemoryWritten || result.Usage != (core.Usage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13}) {
				t.Fatalf("terminal result=%+v", result)
			}
			if result.Silent != (name == StaySilentToolName) || result.StaySilentCalled != result.Silent || result.Banned != (name == security.BanUserToolName) {
				t.Fatalf("wrong control: %+v", result)
			}
			if name == "exhaust" && !strings.Contains(result.Content, "达到最大迭代次数") {
				t.Fatalf("limit: %+v", result)
			}
			var ids []string
			for _, m := range result.Transcript {
				if m.Role == "tool" {
					ids = append(ids, m.ToolCallID)
				}
			}
			rows, err := e.ToolHistory.Export(ctx)
			if len(ids) != 2 || ids[0] != write.Name() || ids[1] != name || len(session.Snapshot()) != 0 || err != nil || len(rows) != 2 || rows[0].State != "complete" || rows[1].State != "complete" {
				t.Fatalf("private ids=%v public=%+v archive=%+v error=%v", ids, session.Snapshot(), rows, err)
			}
		})
	}
}
