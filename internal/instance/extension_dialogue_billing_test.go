//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// Only the model router and the controlled dialogue provider are installed.
// The host supplies the billing client; prices belong to this instance.
func TestPluginDialogueTypeScriptBilling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	m := testManagerWithGlobal(t, map[string]string{"ALCYONE_BASE_URL": server.URL, "ALCYONE_SERVICE_TOKEN": "fixture-billing"})
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	id := create(t, m, "paid-dialogue").ID
	config := m.instances[id].config
	must(config.Update("BILLING_ENABLED", "true", false))
	must(config.Update("BILLING_PROMPT_PRICE_PER_MILLION", "1000000", false))
	must(config.Update("BILLING_COMPLETION_PRICE_PER_MILLION", "2000000", false))
	model := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, id, model.server.URL)
	rt := enabledRuntime(t, m, id)
	graph := rt.assembly.lifecycle
	if _, found := graph.Status(agentservice.Name); found || rt.Engine != nil {
		t.Fatal("unexpected native agent")
	}
	must(m.RegisterControlledAgent(ctx, dialogueAgentFixture(t, id, nil)))
	var client agentservice.Client
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)

	actor := security.Principal{Platform: "fixture", UserID: "fixture-payer"}
	ledger := &agentservice.BillingRunState{Platform: actor.Platform, ExternalID: actor.UserID, TaskID: "chain", BillingActive: true}
	in := agentservice.DialogueInput{SessionID: "fixture-session", Actor: actor, Text: "question", Billing: ledger}
	interrupted, interrupt := context.WithCancel(ctx)
	defer interrupt()
	turns := []string{"first", "second", "cancel", "lock"}
	const path = "/v1/billing/llm/reservations"
	const minHold = 2048 * 2 // the fixture requests up to 2048 completion tokens
	const cost = 1 + 2*2     // one prompt token and two completion tokens
	var holds, commits atomic.Int32
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-billing" {
			t.Error("unexpected billing credentials")
		}
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case "/v1/balance":
			var req billing.LLMReserveRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Platform != actor.Platform || req.ExternalID != actor.UserID {
				t.Error("balance refreshed for the wrong payer")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true, BalanceMinor: 700}})
			return
		case path:
			var req billing.LLMReserveRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Platform != actor.Platform || req.ExternalID != actor.UserID || req.AmountMinor < minHold {
				t.Errorf("invalid reservation: amount=%d", req.AmountMinor)
			}
			if req.TaskID == "refused" {
				result.Decision = billing.DecisionInsufficient
				break
			}
			i := holds.Add(1) - 1
			if req.TaskID != ledger.TaskID || req.CallID != fmt.Sprintf("call_chain_%d", i) || r.Header.Get("Idempotency-Key") != fmt.Sprintf("res_fixture_chain_%d", i) || model.calls.Load() != i {
				t.Errorf("invalid or late reservation for turn %d: calls=%d", i, model.calls.Load())
			}
			result.Decision, result.ReservationID = billing.DecisionReserved, fmt.Sprintf("hold-%d", i)
		default:
			i := commits.Add(1) - 1
			var req struct {
				Actual int64 `json:"actual_minor"`
			}
			if int(i) >= len(turns) || r.URL.Path != fmt.Sprintf("%s/hold-%d/commit", path, i) || json.NewDecoder(r.Body).Decode(&req) != nil || req.Actual != cost || model.calls.Load() != i+1 {
				t.Errorf("unexpected settlement %s amount=%d", r.URL.Path, req.Actual)
				http.Error(w, "unexpected settlement", http.StatusBadRequest)
				return
			}
			// The model has completed, but its answer has not been handed back.
			switch turns[i] {
			case "cancel":
				interrupt()
			case "lock":
				if err := rt.security.Access.Lock(actor, "fixture lock"); err != nil {
					t.Error(err)
				}
			}
			result.Status = billing.StatusCommitted
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	})

	for _, mode := range []string{"missing ledger", "wrong payer", "insufficient funds"} {
		bad, want := in, pluginlife.ErrOperation
		switch mode {
		case "missing ledger":
			bad.Billing = nil
		case "wrong payer":
			bad.Actor.UserID = "other-actor"
		case "insufficient funds":
			bad.Billing = &agentservice.BillingRunState{Platform: actor.Platform, ExternalID: actor.UserID, TaskID: "refused", BillingActive: true}
			want = billing.ErrInsufficientFunds
		}
		out := client.Dialogue(ctx, bad, func(context.Context, string) error { t.Error(mode + " streamed a reply"); return nil })
		if !errors.Is(out.Error, want) || !out.Silent || out.Content != "" || out.Usage != (core.Usage{}) || holds.Load() != 0 || commits.Load() != 0 || model.calls.Load() != 0 {
			t.Fatalf("%s: %+v holds=%d commits=%d calls=%d", mode, out, holds.Load(), commits.Load(), model.calls.Load())
		}
	}

	for i, mode := range turns {
		call := ctx
		if mode == "cancel" {
			call = interrupted
		}
		n := i + 1
		var stream strings.Builder
		out := client.Dialogue(call, in, func(_ context.Context, text string) error {
			if ledger.Receipt().IterationsBilled != n {
				t.Error("answer streamed before settlement")
			}
			stream.WriteString(text)
			return nil
		})
		// Cancellation may return before the independent settlement worker.
		if !ledger.Wait(ctx) {
			t.Fatalf("%s: settlement did not finish", mode)
		}
		receipt := ledger.Receipt()
		if holds.Load() != int32(n) || commits.Load() != int32(n) || model.calls.Load() != int32(n) || receipt.IterationsBilled != n || receipt.TotalBilledMinor != int64(n*cost) ||
			ledger.Usage() != (core.Usage{PromptTokens: n, CompletionTokens: 2 * n, TotalTokens: 3 * n}) || out.Usage != (core.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3}) {
			t.Fatalf("%s: calls=%d holds=%d commits=%d receipt=%+v ledger=%+v turn=%+v", mode, model.calls.Load(), holds.Load(), commits.Load(), receipt, ledger.Usage(), out)
		}
		switch mode {
		case "cancel", "lock":
			want := security.ErrLocked
			if mode == "cancel" {
				want = context.Canceled
			}
			if stream.Len() != 0 || out.Content != "" || !out.Silent || !errors.Is(out.Error, want) {
				t.Fatalf("%s: %+v streamed=%d", mode, out, stream.Len())
			}
		default:
			if out.Error != nil || out.Content != "official-reply" || stream.String() != out.Content || receipt.LastBalanceMinor != 700 {
				t.Fatalf("%s: %+v stream=%q balance=%d", mode, out, stream.String(), receipt.LastBalanceMinor)
			}
		}
	}
	if requests, tokens := modelUsageTotals(t, rt); requests != int64(len(turns)) || tokens != int64(ledger.Usage().TotalTokens) {
		t.Fatalf("model usage: requests=%d tokens=%d ledger=%+v", requests, tokens, ledger.Usage())
	}
}
