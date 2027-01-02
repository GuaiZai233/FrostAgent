package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func billedDialogue(t *testing.T, e *Engine, balance func()) (*BillingRunState, *atomic.Int32) {
	t.Helper()
	var commits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/v1/billing/llm/reservations"
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case base:
			var req billing.LLMReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			result.Decision, result.ReservationID = billing.DecisionReserved, req.CallID
		case base + "/call_fixture_0/commit", base + "/call_fixture_1/commit":
			commits.Add(1)
			result.Status = billing.StatusCommitted
		case "/v1/balance":
			if balance != nil {
				balance()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true}})
			return
		default:
			t.Errorf("unexpected billing operation %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	t.Cleanup(server.Close)
	e.BillingClient = billing.NewClient(server.URL, "fixture", 3*time.Second)
	e.BillingConfig = billing.Config{Enabled: true, Timeout: 3 * time.Second}
	return &BillingRunState{Platform: "fixture", ExternalID: "actor", TaskID: "fixture", BillingActive: true}, &commits
}

func TestDialogueBillingAccessAudit(t *testing.T) {
	for _, mode := range []string{"output", "argument", "locked", "balance"} {
		t.Run(mode, func(t *testing.T) {
			logs.Init(100)
			logs.Clear()
			control := security.NewController(t.TempDir())
			corrupt := func() {
				if err := os.WriteFile(control.Access.Path(), []byte("{broken"), 0600); err != nil {
					t.Error(err)
				}
			}
			e := &Engine{MaxIterations: 1, Security: control, ToolRegistry: map[string]ToolExecutor{"probe": injectionTool{name: "probe", execute: func() (string, error) {
				t.Error("executed a rejected tool")
				return "", nil
			}}}}
			state, commits := billedDialogue(t, e, func() {
				if mode == "balance" {
					corrupt()
				}
			})
			run := RunContext{ActorPlatform: state.Platform, ActorUserID: state.ExternalID, Billing: state}
			e.Provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				switch mode {
				case "locked":
					if err := control.Access.Lock(runActor(run), "revoked"); err != nil {
						t.Error(err)
					}
				case "output", "argument":
					corrupt()
				}
				if mode == "argument" {
					return injectionCalls("probe"), nil
				}
				return finalInjection("private draft"), nil
			})
			out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, run)
			if commits.Load() != 1 || strings.Contains(out.Content, "private draft") || out.finalMessage != nil {
				t.Fatalf("commits=%d result=%+v", commits.Load(), out)
			}
			wantWarn := "模型输出因安全审查服务异常被拦截:"
			if mode == "argument" {
				wantWarn = "工具入参因安全审查服务异常被阻止: tool=probe"
			} else if mode == "locked" {
				wantWarn = "模型输出被安全控制拦截:"
			}
			var failures, warnings []string
			for _, entry := range logs.Snapshot() {
				if entry.Level == logs.ERROR && strings.Contains(entry.Content, "安全控制存储状态异常 (Fail-Closed):") {
					failures = append(failures, extractEvalID(entry.Content))
				}
				if entry.Level == logs.WARN && strings.Contains(entry.Content, wantWarn) {
					warnings = append(warnings, extractEvalID(entry.Content))
				}
			}
			if len(warnings) != 1 || warnings[0] == "" {
				t.Errorf("wrong stage audit: errors=%v warnings=%v", failures, warnings)
			}
			if mode == "locked" {
				if len(failures) != 0 || !out.Silent || out.Content != "" || !errors.Is(out.Error, security.ErrLocked) {
					t.Errorf("lock was not silent: %+v", out)
				}
				return
			}
			if len(failures) != 1 || len(warnings) != 1 || failures[0] != warnings[0] {
				t.Errorf("missing correlated failure: errors=%v warnings=%v", failures, warnings)
			}
			if mode != "argument" {
				assertReferencedError(t, e.Log(), out.Content, "安全审查失败：服务暂时不可用，模型输出已拦截")
				if !out.OutputBlocked || out.Silent {
					t.Errorf("notice was suppressed: %+v", out)
				}
			}
		})
	}
}

func TestDialogueBillingInterruptedDraft(t *testing.T) {
	for _, tc := range []struct {
		name  string
		role  core.MessageRole
		draft string
	}{
		{"assistant", core.RoleAssistant, "undelivered-draft"},
		{"user", core.RoleUser, "undelivered-draft"},
		{"empty role", "", "undelivered-draft"},
		{"tool", core.RoleTool, "undelivered-draft"},
		{"silent", core.RoleUser, AssistantSilentMarker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			defer resume()
			s := &admissionSession{respond: func(out *core.ChatResponse) {
				out.Message.Role, out.Message.Content = tc.role, tc.draft
			}}
			models, _ := admissionModels(t, s)
			e := &Engine{MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil), Models: models, Provider: models.Dialogue(3 * time.Second)}
			state, commits := billedDialogue(t, e, sync.OnceFunc(func() { close(started); <-proceed }))
			session := e.SessionManager.GetOrCreate("private:fixture")
			first := session.ReserveSequenceTurn("sender", true, false)
			done := make(chan AgentRunResult, 1)
			go func() { done <- injectionRun(e, session, first, "durable-input", state) }()
			receiveInjection(t, started)
			next := session.ReserveSequenceTurn("sender", true, false)
			resume()
			old := receiveInjection(t, done)
			if !old.Silent || old.Content != "" || !errors.Is(old.Error, context.Canceled) || transcriptContains(convertToCoreMessages(old.Transcript), tc.draft) {
				t.Errorf("interrupted result: silent=%t err=%v draft=%t", old.Silent, old.Error, transcriptContains(convertToCoreMessages(old.Transcript), tc.draft))
			}
			out := injectionRun(e, session, next, "next-input", nil)
			msgs := s.last.Load().Messages
			if out.Error != nil || commits.Load() != 2 || out.Usage.TotalTokens != 6 || !transcriptContains(msgs, "durable-input") || !transcriptContains(msgs, "next-input") || transcriptContains(msgs, tc.draft) {
				t.Fatalf("successor: err=%v commits=%d usage=%v draft=%t", out.Error, commits.Load(), out.Usage, transcriptContains(msgs, tc.draft))
			}
		})
	}
}
