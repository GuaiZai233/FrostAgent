package agentservice

import (
	"context"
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
)

type billingProvider func(context.Context, core.ChatRequest) (*core.ChatResponse, error)

func (f billingProvider) Chat(ctx context.Context, request core.ChatRequest) (*core.ChatResponse, error) {
	return f(ctx, request)
}

func TestBillingReservationOwnership(t *testing.T) {
	for _, mode := range []string{"pending", "reserved", "guard", "parallel", "committing", "guard during commit", "panic", "panic before model", "panic after commit", "welcome", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(wait)
			defer cancel()
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			var revoked atomic.Bool
			var reserves, calls, commits, releases atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const base = "/v1/billing/llm/reservations"
				result := billing.LLMReservationResult{BalanceMinor: 20}
				switch r.URL.Path {
				case base:
					reserves.Add(1)
					if mode == "pending" {
						close(started)
						<-proceed
					}
					result.Decision, result.ReservationID = billing.DecisionReserved, "fixture-hold"
					if mode == "invalid" {
						result.ReservationID = ""
					}
					if mode == "welcome" {
						result.Decision, result.ReservationID = billing.DecisionWelcome, ""
					}
				case base + "/fixture-hold/commit":
					if commits.Add(1) == 1 && (mode == "committing" || mode == "guard during commit") {
						close(started)
						<-proceed
					}
				case base + "/fixture-hold/release":
					releases.Add(1)
					want := billing.ReasonRequestCancelled
					if mode == "panic" {
						want = billing.ReasonModelFailed
					}
					var body struct {
						Reason string `json:"reason"`
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Reason != want {
						t.Errorf("release reason %q", body.Reason)
					}
				default:
					t.Errorf("unexpected operation %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()
			defer resume()
			meter := NewBilling(billing.NewClient(server.URL, "fixture-token", 3*time.Second), billing.Config{Enabled: true, Timeout: 3 * time.Second}, nil)
			state := &BillingRunState{Platform: "fixture", ExternalID: "private-payer", TaskID: "fixture-turn", BillingActive: true}
			provider := billingProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				calls.Add(1)
				if mode == "panic" {
					panic("provider unavailable")
				}
				return &core.ChatResponse{Message: core.ChatMessage{Content: "answer"}, Usage: &core.Usage{PromptTokens: 2, CompletionTokens: 4, TotalTokens: 6}}, nil
			})
			request := core.ChatRequest{Model: "fixture", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "private-prompt"}}}
			var call PreparedCall
			var err error
			prepared := make(chan struct{})
			go func() {
				call, err = meter.Prepare(ctx, state, provider, request, "fixture")
				close(prepared)
			}()
			await := func(done <-chan struct{}) {
				t.Helper()
				select {
				case <-done:
				case <-wait.Done():
					t.Fatal("billing worker stalled")
				}
			}
			if mode == "pending" {
				await(started)
				cancel()
			}
			await(prepared)
			if mode == "pending" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("pending charge: %v", err)
				}
				resume()
			} else if mode == "invalid" {
				if err == nil {
					t.Fatal("empty reservation accepted")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			defer call.Cancel()
			if raw, err := json.Marshal([]any{meter, state, call}); err != nil || string(raw) != "[{},{},{}]" {
				t.Fatal("exposed billing or request data")
			}
			if mode == "reserved" {
				cancel()
			}
			if mode == "guard" {
				revoked.Store(true)
			}
			var replies atomic.Int32
			invoke := func() {
				out, modelErr, commitErr := call.Chat(func(context.Context) bool {
					if mode == "panic before model" || mode == "panic after commit" && commits.Load() > 0 {
						panic("interruption guard")
					}
					return revoked.Load()
				})
				if commitErr != nil {
					t.Error(commitErr)
				}
				if out != nil || modelErr == nil {
					replies.Add(1)
				}
			}
			if mode == "parallel" {
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(invoke)
				}
				wg.Wait()
			} else if mode == "committing" || mode == "guard during commit" {
				finished := make(chan struct{})
				go func() { invoke(); close(finished) }()
				await(started)
				if mode == "committing" {
					cancel()
					await(finished)
				} else {
					revoked.Store(true)
				}
				resume()
				await(finished)
			} else if mode != "reserved" {
				invoke()
			}
			// An abandoned prepared call must release its hold without relying
			// on a later invocation or the defer above.
			if !state.Wait(wait) {
				t.Fatal("reservation still pending")
			}
			copyOfCall := call
			copyOfCall.Cancel()
			invoke()
			var wantCalls, wantReplies, wantCommits, wantReleases, wantTokens int32
			switch mode {
			case "pending", "reserved", "guard", "panic before model":
				wantReleases = 1
			case "panic":
				wantCalls, wantReleases = 1, 1
			case "committing", "guard during commit", "panic after commit":
				wantCalls, wantCommits, wantTokens = 1, 1, 6
			case "parallel":
				wantCalls, wantReplies, wantCommits, wantTokens = 1, 1, 1, 6
			case "welcome":
				wantCalls, wantReplies, wantTokens = 1, 1, 6
			}
			receipt := state.Receipt()
			if reserves.Load() != 1 || calls.Load() != wantCalls || replies.Load() != wantReplies || commits.Load() != wantCommits || releases.Load() != wantReleases || receipt.IterationsBilled != int(wantCommits) || state.Usage().TotalTokens != int(wantTokens) || receipt.WelcomeGranted != (mode == "welcome") {
				t.Fatalf("calls=%d replies=%d commits=%d releases=%d receipt=%+v usage=%+v", calls.Load(), replies.Load(), commits.Load(), releases.Load(), receipt, state.Usage())
			}
		})
	}
}

func TestBillingBoundedOutputReservation(t *testing.T) {
	var reserved, charged atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case "/v1/billing/llm/reservations":
			var req billing.LLMReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			reserved.Store(req.AmountMinor)
			result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
		case "/v1/billing/llm/reservations/hold/commit":
			var body map[string]int64
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			charged.Store(body["actual_minor"])
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	defer server.Close()
	prompt, completion := int64(0), int64(1_000_000)
	meter := NewBilling(billing.NewClient(server.URL, "fixture-token", time.Second), billing.Config{
		Enabled: true, Timeout: time.Second, MaxOutputTokens: 100,
		CustomPromptPricePerMillion: &prompt, CustomCompletionPricePerMillion: &completion,
	}, nil)
	state := &BillingRunState{TaskID: "turn", BillingActive: true}
	for _, limit := range []int{8192, 64} {
		provider := billingProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
			if !req.BoundedOutput || req.MaxTokens != limit {
				t.Error("changed the provider's output limit")
			}
			return &core.ChatResponse{Usage: &core.Usage{CompletionTokens: req.MaxTokens, TotalTokens: req.MaxTokens}}, nil
		})
		call, err := meter.Prepare(t.Context(), state, provider, core.ChatRequest{Model: "fixture", BoundedOutput: true, MaxTokens: limit}, "bounded")
		if err != nil {
			t.Fatal(err)
		}
		_, err, commitErr := call.Chat(nil)
		if err != nil || commitErr != nil || charged.Load() != int64(limit) || reserved.Load() != charged.Load() {
			t.Fatalf("limit=%d reserved=%d charged=%d errors=%v %v", limit, reserved.Load(), charged.Load(), err, commitErr)
		}
	}
}

func TestBillingUsesReservedPrice(t *testing.T) {
	const path = "/v1/billing/llm/reservations"
	var charged atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case path:
			result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
		case path + "/hold/commit":
			var payload struct {
				Actual int64 `json:"actual_minor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			charged.Add(payload.Actual)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	defer server.Close()
	price := int64(1_000_000)
	meter := NewBilling(billing.NewClient(server.URL, "fixture-token", time.Second), billing.Config{
		Enabled: true, Timeout: time.Second, CustomPromptPricePerMillion: &price, CustomCompletionPricePerMillion: &price,
	}, nil)
	state := &BillingRunState{TaskID: "turn", BillingActive: true}
	provider := billingProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		return &core.ChatResponse{Usage: &core.Usage{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5}}, nil
	})
	for _, want := range []int64{5, 15} {
		call, err := meter.Prepare(t.Context(), state, provider, core.ChatRequest{Model: "fixture"}, "test")
		if err != nil {
			t.Fatal(err)
		}
		price = 2_000_000
		_, modelErr, commitErr := call.Chat(nil)
		if modelErr != nil || commitErr != nil || charged.Load() != want || state.Receipt().TotalBilledMinor != want {
			t.Fatalf("model=%v commit=%v charged=%d receipt=%+v want=%d", modelErr, commitErr, charged.Load(), state.Receipt(), want)
		}
	}
}

// Cancel at the point where the estimator counts the tool schema, before
// there is any HTTP request or reservation to settle.
type cancelDuringEstimate struct{ cancel context.CancelFunc }

func (v cancelDuringEstimate) MarshalJSON() ([]byte, error) {
	v.cancel()
	return []byte(`"string"`), nil
}

func TestBillingCanceledDuringEstimate(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Decision: billing.DecisionWelcome}})
	}))
	defer server.Close()
	meter := NewBilling(billing.NewClient(server.URL, "fixture-token", time.Second), billing.Config{Enabled: true, Timeout: time.Second}, nil)
	state := &BillingRunState{BillingActive: true, TaskID: "fixture-turn"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := core.ChatRequest{Tools: []core.Tool{{Name: "fixture", Parameters: map[string]any{"type": cancelDuringEstimate{cancel}}}}}
	call, err := meter.Prepare(ctx, state, nil, request, "fixture")
	call.Cancel()
	wait, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if !state.Wait(wait) || !errors.Is(err, context.Canceled) || requests.Load() != 0 || state.Receipt().WelcomeGranted || state.NextCall() != 0 {
		t.Fatalf("canceled estimate: err=%v requests=%d receipt=%+v", err, requests.Load(), state.Receipt())
	}
}

func TestChargedCallWithoutClientFailsClosed(t *testing.T) {
	var calls int
	provider := billingProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		return &core.ChatResponse{}, nil
	})
	var meter Billing
	state := &BillingRunState{BillingActive: true}
	if _, err := meter.Prepare(t.Context(), state, provider, core.ChatRequest{}, "fixture"); err == nil || !strings.Contains(err.Error(), "billing") || calls != 0 {
		t.Fatalf("unexpected charged call: %v", err)
	}
	call, err := meter.Prepare(t.Context(), nil, provider, core.ChatRequest{}, "exempt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err, commitErr := call.Chat(nil); err != nil || commitErr != nil || calls != 1 {
		t.Fatalf("exempt call: %v, %v", err, commitErr)
	}
}
