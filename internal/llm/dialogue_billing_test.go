package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestInjectionBillingDuringReservation(t *testing.T) {
	for _, mode := range []string{"sufficient", "held funds", "still insufficient", "interrupted again", "locked during release"} {
		t.Run(mode, func(t *testing.T) { injectionBillingDuringReservation(t, mode) })
	}
}

func injectionBillingDuringReservation(t *testing.T, mode string) {
	heldFunds := mode != "sufficient"
	pending, proceed, committed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	refused := make(chan struct{})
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
				if heldFunds {
					result.Decision, result.BalanceMinor = billing.DecisionInsufficient, 20
					close(refused)
				} else {
					result.ReservationID = "current"
				}
			case "call_fixture_2":
				if !heldFunds || releases.Load() != 1 || r.Header.Get("Idempotency-Key") != "res_fixture_fixture_2" {
					t.Error("retry did not wait for release or reused an idempotency key")
				}
				if mode == "still insufficient" {
					result.Decision, result.BalanceMinor = billing.DecisionInsufficient, 99
				} else {
					result.ReservationID = "current"
				}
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
	if mode == "locked during release" {
		engine.Security = security.NewController(t.TempDir())
	}
	invoke := func(turn *SessionTurn, input string, ledger *BillingRunState) AgentRunResult {
		turn.Wait()
		defer turn.Done()
		messages, current, _ := s.PrepareTurnMessages(turn, input, input+" transient-background", ledger)
		return engine.RunMessagesWithContext(messages, RunContext{SessionID: s.ID(), Epoch: turn.Epoch(), Turn: turn, Billing: current,
			ActorPlatform: state.Platform, ActorUserID: state.ExternalID})
	}
	first := s.ReserveSequenceTurn("sender", true, false)
	results := make(chan AgentRunResult, 1)
	go func() { results <- invoke(first, "first", state) }()
	receiveInjection(t, pending)
	next := s.ReserveSequenceTurn("sender", true, false)
	if old := receiveInjection(t, results); !old.Silent || old.Content != "" {
		t.Fatal("interrupted turn returned a reply")
	}
	go func() { results <- invoke(next, "second", nil) }()
	if heldFunds {
		receiveInjection(t, refused)
	} else {
		receiveInjection(t, committed)
	}
	if mode == "interrupted again" {
		third := s.ReserveSequenceTurn("sender", true, false)
		defer third.Done()
		if current := receiveInjection(t, results); !current.Silent || !errors.Is(current.Error, context.Canceled) {
			t.Fatalf("canceled successor: %+v", current)
		}
		resume()
		wait, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if !state.Wait(wait) || releases.Load() != 1 || calls.Load() != 0 || commits.Load() != 0 || state.NextCall() != 2 {
			t.Error("canceled successor retried or leaked a reservation")
		}
		return
	}
	if mode == "locked during release" {
		if err := engine.Security.Access.Lock(security.Principal{Platform: state.Platform, UserID: state.ExternalID}, "locked before retry"); err != nil {
			t.Fatal(err)
		}
	}
	resume()
	current := receiveInjection(t, results)
	if mode == "locked during release" {
		if !current.Silent || current.SilenceReason != "security_block" || state.NextCall() != 2 || calls.Load() != 0 || releases.Load() != 1 || commits.Load() != 0 {
			t.Fatalf("locked successor retried: result=%+v releases=%d", current, releases.Load())
		}
		return
	}
	if mode == "still insufficient" {
		if !errors.Is(current.Error, billing.ErrInsufficientFunds) || !strings.Contains(current.Content, billing.FormatInsufficientFundsMessage(99)) || calls.Load() != 0 || commits.Load() != 0 || releases.Load() != 1 || state.NextCall() != 3 {
			t.Fatalf("unexpected final refusal: %+v", current)
		}
		return
	}
	if current.Content != "done" || current.Usage.TotalTokens != 3 || calls.Load() != 1 || commits.Load() != 1 || releases.Load() != 1 || refreshes.Load() != 1 || state.Receipt().LastBalanceMinor != 99 {
		t.Fatalf("calls=%d commits=%d releases=%d refreshes=%d receipt=%+v", calls.Load(), commits.Load(), releases.Load(), refreshes.Load(), state.Receipt())
	}
}

func TestInjectionBillingCancelsAccess(t *testing.T) {
	t.Run("at entry", func(t *testing.T) { cancelBlockedAccess(t, false) })
	t.Run("after reserve", func(t *testing.T) { cancelBlockedAccess(t, true) })
}

func cancelBlockedAccess(t *testing.T, afterReserve bool) {
	t.Helper()
	db, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := db.SQL.(*sql.DB)
	pool.SetMaxOpenConns(1)
	occupied := make(chan *sql.Conn, 1)
	var releases, calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const path = "/v1/billing/llm/reservations"
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case path:
			if !afterReserve {
				t.Error("reserved before entering the turn")
				return
			}
			conn, err := pool.Conn(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			occupied <- conn
			result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
		case path + "/hold/release":
			releases.Add(1)
			result.Status = billing.StatusReleased
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	defer server.Close()
	e := &Engine{
		Security: security.NewControllerSQL(db), MaxIterations: 1, SessionManager: NewInactiveSessionManager(nil),
		BillingClient: billing.NewClient(server.URL, "fixture-token", time.Second),
		BillingConfig: billing.Config{Enabled: true, Timeout: time.Second},
		Provider: injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
			calls.Add(1)
			return textResponse("unexpected"), nil
		}),
	}
	state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-actor", TaskID: "turn", BillingActive: true}
	s := e.SessionManager.GetOrCreate("private:fixture")
	first := s.ReserveSequenceTurn("sender", true, false)
	done := make(chan AgentRunResult, 1)
	var wantReleases int32
	if afterReserve {
		wantReleases = 1
	} else {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		occupied <- conn
	}
	waits := pool.Stats().WaitCount
	go func() {
		first.Wait()
		messages, _, _ := s.PrepareTurnMessages(first, "question", "question", state)
		result := e.RunMessagesWithContext(messages, RunContext{
			SessionID: s.ID(), Epoch: first.Epoch(), Turn: first, Billing: state,
			ActorPlatform: state.Platform, ActorUserID: state.ExternalID,
		})
		first.Done()
		done <- result
	}()
	conn := receiveInjection(t, occupied)
	defer conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for pool.Stats().WaitCount == waits {
		if time.Now().After(deadline) {
			t.Fatal("access check did not wait for the connection")
		}
		time.Sleep(time.Millisecond)
	}
	next := s.ReserveSequenceTurn("sender", true, false)
	acquired := make(chan struct{})
	go func() { next.Wait(); close(acquired); next.Done() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if !state.Wait(ctx) || releases.Load() != wantReleases || calls.Load() != 0 || state.Usage().TotalTokens != 0 || state.Receipt().IterationsBilled != 0 {
		t.Fatalf("releases=%d models=%d receipt=%+v", releases.Load(), calls.Load(), state.Receipt())
	}
	select {
	case <-acquired:
	case <-ctx.Done():
		t.Fatal("interrupted access check still holds the sender queue")
	}
	if old := receiveInjection(t, done); !old.Silent || old.Content != "" || old.SilenceReason != "canceled" || !errors.Is(old.Error, context.Canceled) {
		t.Fatalf("interrupted turn returned content or a non-cancellation result: %+v", old)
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
