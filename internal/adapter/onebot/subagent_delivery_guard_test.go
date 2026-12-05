package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

func TestSubagentNativeWritesRecheckDestination(t *testing.T) {
	for _, tc := range []struct{ name, kind, key, value, messages, first string }{
		{"tool split", "tool", "SILENT_IGNORE_USER_IDS", "11", `[{"type":"plain","text":"prefix"},{"type":"file","url":"https://example.invalid/suffix"}]`, "send_group_msg"},
		{"final fallback", "final", "GROUP_REPLY_ON_MENTION", "false", `[{"type":"file","url":"https://example.invalid/fixture"}]`, "upload_group_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := newTestScopeWithEnv(t, map[string]string{"GROUP_REPLY_ON_MENTION": "true"})
			defer scope.Cancel()
			writes := make(chan string, 8)
			conn := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
				writes <- action.Action
				if err := scope.Config.Update(tc.key, tc.value, false); err != nil {
					t.Error(err)
				}
				if tc.kind == "final" {
					// The rejected upload normally falls back to a file segment.
					return oneBotAPIResponse{Status: "failed", RetCode: 1404}
				}
				return qqOK(1)
			})
			conn.Scope = scope
			engine := newTestEngine(runtimeInjectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if tc.kind == "final" {
					return subagentFixtureAnswer(`{"messages":` + tc.messages + `}`)
				}
				if req.Messages[len(req.Messages)-1].ToolCallID == "fixture-send" {
					return subagentFixtureAnswer("must not be delivered after revocation")
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
					ID: "fixture-send", Type: "function", Function: core.ToolCallFunction{Name: qqextend.ToolName, Arguments: `{"action":"send","arguments":{"messages":` + tc.messages + `}}`},
				}}}}, nil
			}))
			engine.ToolRegistry[qqextend.ToolName] = tools.QQTool()
			engine.Scope = scope
			engine.Security = security.NewController(t.TempDir())
			event := model.OneBotEvent{MessageType: "group", GroupID: 22, SelfID: 99, UserID: 11}
			conn.groupCache[event.GroupID] = cachedGroupInfo{Name: "fixture", ExpiresAt: time.Now().Add(time.Hour)}
			session := engine.SessionManager.GetOrCreate(conn.historyKey(event))
			dest := newSubagentDestination(conn, engine, session, session.Epoch(), oneBotSenderLane(event.UserID), event, nil)
			dest.complete(context.Background(), llm.SubagentTicket{TaskID: "fixture-task", Agent: "Coder"}, llm.SubagentReport{Status: llm.SubagentStatusOK}, nil)
			if len(writes) != 1 || <-writes != tc.first {
				t.Fatalf("expected only the first authorized %s", tc.first)
			}
		})
	}
}

func TestSubagentWakeModelFailureNotice(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%t", revoke), func(t *testing.T) {
			scope := newTestScopeWithEnv(t, nil)
			defer scope.Cancel()
			engine := newTestEngine(runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				if revoke {
					if err := scope.Config.Update("SILENT_IGNORE_USER_IDS", "11", false); err != nil {
						t.Error(err)
					}
				}
				return nil, errors.New("private provider detail")
			}))
			writes := make(chan string, 4)
			conn := qqCrossSessionConnection(t, func(action model.OneBotAction) oneBotAPIResponse {
				writes <- fmt.Sprint(action.Params)
				return qqOK(1)
			})
			conn.Scope, engine.Scope = scope, scope
			engine.Security = security.NewController(t.TempDir())
			event := model.OneBotEvent{MessageType: "private", SelfID: 99, UserID: 11}
			session := engine.SessionManager.GetOrCreate(conn.historyKey(event))
			dest := newSubagentDestination(conn, engine, session, session.Epoch(), oneBotSenderLane(event.UserID), event, nil)
			dest.complete(context.Background(), llm.SubagentTicket{TaskID: "fixture-task", Agent: "Coder"}, llm.SubagentReport{Status: llm.SubagentStatusPartial, Report: "private report"}, nil)
			if revoke {
				if len(writes) != 0 {
					t.Fatal("wake wrote to a revoked destination")
				}
				return
			}
			if len(writes) != 1 {
				t.Fatalf("got %d writes, want one", len(writes))
			}
			if got := <-writes; !strings.Contains(got, "fixture-task 部分完成") || strings.Contains(got, "private") {
				t.Fatalf("unexpected failure notice: %s", got)
			}
		})
	}
}

func TestSubagentWakeDeniedFundsDeliversChildReceiptOnce(t *testing.T) {
	service, state := mockAlcyoneBillingServer(t)
	defer service.Close()
	state.reserveHandler = func(w http.ResponseWriter, r *http.Request) {
		state.reserveCount++
		var req billing.LLMReserveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		res := billing.LLMReservationResult{ReservationID: req.CallID, Decision: billing.DecisionReserved, BalanceMinor: 10000}
		if strings.HasPrefix(req.TaskID, "sat_") && strings.HasSuffix(req.CallID, "_1") {
			res = billing.LLMReservationResult{Decision: billing.DecisionInsufficient}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": res})
	}
	engine := newTestEngine(runtimeInjectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		var resp *core.ChatResponse
		switch {
		case last.Role == core.RoleUser && strings.Contains(fmt.Sprint(last.Content), "barrier"):
			resp, _ = subagentFixtureAnswer("next ordinary reply")
		case last.Role == core.RoleUser:
			resp, _ = subagentFixtureDelegate()
		case last.ToolCallID == "original-delegation":
			var accepted struct {
				Accepted []llm.SubagentTicket `json:"accepted"`
			}
			if err := json.Unmarshal([]byte(fmt.Sprint(last.Content)), &accepted); err != nil || len(accepted.Accepted) != 1 {
				return nil, fmt.Errorf("invalid ticket: %v", last.Content)
			}
			resp, _ = subagentFixtureAnswer(accepted.Accepted[0].TaskID)
		default:
			t.Error("an unfunded wake reached the model")
			return nil, errors.New("unexpected model call")
		}
		resp.Usage = &core.Usage{PromptTokens: 7, CompletionTokens: 1, TotalTokens: 8}
		return resp, nil
	}))
	engine.SubagentProvider = runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		resp, _ := subagentFixtureAnswer("private child report")
		resp.Usage = &core.Usage{PromptTokens: 33, CompletionTokens: 2, TotalTokens: 35}
		return resp, nil
	})
	engine.ToolRegistry[llm.SubagentToolName] = tools.SubAgentTool(engine)
	engine.BillingClient = billing.NewClient(service.URL, "fixture-token", 3*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, MaxOutputTokens: 100, Timeout: 3 * time.Second, SafetyMultiplier: 1.2}
	srv, url := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sendSubagentFixtureMessage(t, conn, 1, "delegate a task")
	message := func() string {
		a := readPokeSendAndAck(t, conn)
		return fmt.Sprint(a.Params.(map[string]any)["message"])
	}
	parent := message()
	ticket, _, _ := strings.Cut(parent, "\n")
	if !strings.HasPrefix(ticket, "sat_") || !strings.Contains(parent, "输入: 14, 输出: 2") {
		t.Fatalf("unexpected parent receipt: %s", parent)
	}
	wake := message()
	if !strings.Contains(wake, ticket+" 已完成") || !strings.Contains(wake, "余额不足") || strings.Contains(wake, "private child report") || strings.Count(wake, "输入: 33, 输出: 2") != 1 {
		t.Fatalf("unexpected wake notice and receipt: %s", wake)
	}
	// The next turn in this lane can run only after the wake's deferred
	// receipt handling: a duplicate receipt would arrive before this reply.
	sendSubagentFixtureMessage(t, conn, 2, "barrier")
	if got := message(); !strings.Contains(got, "next ordinary reply") || strings.Contains(got, "输入: 33, 输出: 2") {
		t.Fatalf("duplicate or inherited wake receipt: %s", got)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.reserveCount != 5 || state.commitCount != 4 || state.releaseCount != 0 {
		t.Fatalf("reserve=%d commit=%d release=%d", state.reserveCount, state.commitCount, state.releaseCount)
	}
}
