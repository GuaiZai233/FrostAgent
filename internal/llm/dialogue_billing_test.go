package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestInjectionBillingDuringReservation(t *testing.T) {
	pending, proceed, committed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	var calls, commits, releases, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/v1/billing/llm/reservations"
		result := billing.LLMReservationResult{BalanceMinor: 50}
		switch r.URL.Path {
		case base:
			var req billing.LLMReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			result.Decision = billing.DecisionReserved
			switch req.CallID {
			case "call_fixture_0":
				close(pending)
				<-proceed
				result.ReservationID = "old"
			case "call_fixture_1":
				result.ReservationID = "current"
			default:
				t.Errorf("unexpected call %q", req.CallID)
			}
		case base + "/old/release":
			releases.Add(1)
		case base + "/current/commit":
			if commits.Add(1) == 1 {
				close(committed)
			}
		case "/v1/balance":
			if releases.Load() != 1 {
				t.Error("refreshed balance before the late reservation was released")
			}
			refreshes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true, BalanceMinor: 99}})
			return
		default:
			t.Errorf("unexpected operation %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	defer server.Close()
	defer resume()
	engine := &Engine{
		MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil),
		BillingClient: billing.NewClient(server.URL, "fixture-token", 5*time.Second),
		BillingConfig: billing.Config{Enabled: true, Timeout: 5 * time.Second},
		Provider: injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			calls.Add(1)
			if injectionText(req) != "second transient-background" {
				t.Error("old prompt reached model")
			}
			resp := finalInjection("done")
			resp.Usage = &core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}
			return resp, nil
		}),
	}
	s := engine.SessionManager.GetOrCreate("private:fixture")
	state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-sender", TaskID: "fixture", BillingActive: true}
	first := s.ReserveSequenceTurn("sender", true, false)
	results := make(chan AgentRunResult, 1)
	go func() { results <- injectionRun(engine, s, first, "first", state) }()
	receiveInjection(t, pending)
	next := s.ReserveSequenceTurn("sender", true, false)
	if old := receiveInjection(t, results); !old.Silent || old.Content != "" {
		t.Fatal("interrupted turn returned a reply")
	}
	go func() { results <- injectionRun(engine, s, next, "second", nil) }()
	receiveInjection(t, committed)
	resume()
	current := receiveInjection(t, results)
	if current.Content != "done" || current.Usage.TotalTokens != 3 || calls.Load() != 1 || commits.Load() != 1 || releases.Load() != 1 || refreshes.Load() != 1 || state.Receipt().LastBalanceMinor != 99 {
		t.Fatalf("calls=%d commits=%d releases=%d refreshes=%d receipt=%+v", calls.Load(), commits.Load(), releases.Load(), refreshes.Load(), state.Receipt())
	}
}

func TestDialogueBillingLockDuringReservation(t *testing.T) {
	controller := security.NewController(t.TempDir())
	principal := security.Principal{Platform: "fixture", UserID: "fixture-actor"}
	var reserved, released, called atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const path = "/v1/billing/llm/reservations"
		switch r.URL.Path {
		case path:
			reserved.Add(1)
			if err := controller.Access.Lock(principal, "locked during reserve"); err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Decision: billing.DecisionReserved, ReservationID: "hold"}})
		case path + "/hold/release":
			released.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Status: billing.StatusReleased}})
		case "/v1/balance":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true}})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	engine := &Engine{
		Security: controller, MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil),
		BillingClient: billing.NewClient(server.URL, "fixture-token", time.Second),
		BillingConfig: billing.Config{Enabled: true, Timeout: time.Second},
		Provider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
			called.Add(1)
			return textResponse("unexpected"), nil
		}),
	}
	state := &BillingRunState{Platform: principal.Platform, ExternalID: principal.UserID, TaskID: "turn", BillingActive: true}
	result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, RunContext{
		ActorPlatform: principal.Platform, ActorUserID: principal.UserID, Billing: state,
	})
	if !result.Silent || result.SilenceReason != "security_block" || result.Content != "" || reserved.Load() != 1 || released.Load() != 1 || called.Load() != 0 || state.Usage().TotalTokens != 0 {
		t.Fatalf("silent=%t reason=%s reserved=%d released=%d model calls=%d", result.Silent, result.SilenceReason, reserved.Load(), released.Load(), called.Load())
	}
}
