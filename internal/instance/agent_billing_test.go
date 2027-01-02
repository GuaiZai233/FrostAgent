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
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// A trusted caller prices the actual model target. An already prepared call
// cannot follow a replacement provider even when the client is reused.
func TestPluginAgentBillingWithoutEngine(t *testing.T) {
	for _, mode := range []string{"turn snapshot", "automatic snapshot", "wrapped provider"} {
		t.Run(mode, func(t *testing.T) { agentBillingSwitch(t, mode) })
	}
}

// A model name cannot identify the snapshot that selected it. Exercise both
// sides of the reservation, including a new run with the same model name.
func TestPluginAgentBillingRejectsStaleSelection(t *testing.T) {
	for _, mode := range []string{"missing snapshot", "wrapped after prepare", "same name", "wrong model", "explicit retired"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			m := testManager(t)
			m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
			id := create(t, m, "stale-route").ID
			official, guest := newOfficialModelMock(t), newTSModelMock(t)
			seedInstanceOfficialCatalog(t, m, id, official.server.URL)
			rt := enabledRuntime(t, m, id)
			graph := rt.assembly.lifecycle
			var reserved, released, committed atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const path = "/v1/billing/llm/reservations"
				var result billing.LLMReservationResult
				switch r.URL.Path {
				case path:
					reserved.Add(1)
					if mode == "explicit retired" || mode == "wrong model" {
						result.Decision = billing.DecisionWelcome
					} else {
						result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
					}
				case path + "/hold/release":
					released.Add(1)
				case path + "/hold/commit":
					committed.Add(1)
				default:
					t.Errorf("unexpected billing endpoint %q", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()
			charges := agentservice.NewBilling(billing.NewClient(server.URL, "fixture-billing", time.Second), billing.Config{Enabled: true, Timeout: time.Second}, rt.Scope.Log())
			state := &agentservice.BillingRunState{Platform: "fixture", ExternalID: "fixture-payer", TaskID: "chain", BillingActive: true}
			client := rt.models.client
			var provider core.LLMProvider = client.Dialogue(3 * time.Second)
			adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
			snapshot := client.Snapshot(ctx)
			target, err := snapshot.Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			request := core.ChatRequest{Model: target.UpstreamModel, Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "hello"}}}
			replace := func() {
				t.Helper()
				if err := graph.Disable(modelrouter.PluginID); err != nil {
					t.Fatal(err)
				}
				if mode == "same name" {
					if err := graph.Enable(ctx, modelrouter.PluginID); err != nil {
						t.Fatal(err)
					}
				} else {
					modelFixtureDefinition(t, m, rt, graph, guest.server.URL, modelFixturePluginID)
				}
				adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
			}
			callCtx := ctx
			if mode == "wrapped after prepare" {
				provider = struct{ core.LLMProvider }{provider}
			} else {
				replace()
				if mode == "explicit retired" {
					callCtx = client.WithSnapshot(ctx, snapshot)
				} else if mode == "wrong model" {
					callCtx = client.WithSnapshot(ctx, client.Snapshot(ctx))
				}
			}
			call, err := charges.Prepare(callCtx, state, provider, request, "stale selection")
			if err == nil {
				defer call.Cancel()
				if mode == "wrapped after prepare" {
					replace()
				}
				var response *core.ChatResponse
				var commitErr error
				response, err, commitErr = call.Chat(nil)
				if response != nil || commitErr != nil {
					t.Errorf("unexpected reply or settlement: reply=%t commitErr=%v", response != nil, commitErr)
				}
			}
			if !state.Wait(ctx) || !errors.Is(err, pluginlife.ErrRetired) || state.Receipt().WelcomeGranted || reserved.Load() != released.Load() || committed.Load() != 0 || state.Receipt().TotalBilledMinor != 0 || state.Usage().TotalTokens != 0 || official.calls.Load() != 0 || guest.calls.Load() != 0 {
				t.Fatalf("stale model=%q err=%v Go=%d TS=%d reserved=%d released=%d committed=%d tokens=%d", target.UpstreamModel, err, official.calls.Load(), guest.calls.Load(), reserved.Load(), released.Load(), committed.Load(), state.Usage().TotalTokens)
			}
		})
	}
}

func agentBillingSwitch(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	id := create(t, m, "billed-chat").ID
	official, guest := newOfficialModelMock(t), newTSModelMock(t)
	seedInstanceOfficialCatalog(t, m, id, official.server.URL)
	rt := enabledRuntime(t, m, id)
	graph := rt.assembly.lifecycle
	if _, found := graph.Status(agentservice.Name); found || rt.Engine != nil {
		t.Fatal("unexpected official agent")
	}
	const path = "/v1/billing/llm/reservations"
	var reserves, commits, releases, balances atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-billing" {
			t.Error("billing credentials crossed providers")
		}
		w.Header().Set("Content-Type", "application/json")
		result := billing.LLMReservationResult{BalanceMinor: 700}
		switch r.URL.Path {
		case path:
			i := reserves.Add(1) - 1
			var request billing.LLMReserveRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.AmountMinor <= 0 || request.ExternalID != "fixture-payer" || request.CallID != fmt.Sprintf("call_chain_%d", i) || r.Header.Get("Idempotency-Key") != fmt.Sprintf("res_fixture_chain_%d", i) {
				t.Error("invalid charge identity or duplicate iteration")
			}
			result.Decision, result.ReservationID = billing.DecisionReserved, fmt.Sprintf("hold-%d", i)
			if i == 3 {
				result.Decision, result.ReservationID, result.BalanceMinor = billing.DecisionInsufficient, "", 2
			}
		case path + "/hold-1/release":
			releases.Add(1)
		case "/v1/balance":
			balances.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true, BalanceMinor: 682}})
			return
		default:
			i := commits.Add(1) - 1
			var request struct {
				Actual int64 `json:"actual_minor"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || i > 2 || r.URL.Path != fmt.Sprintf("%s/hold-%d/commit", path, []int{0, 2, 4}[i]) || request.Actual != []int64{5, 8, 5}[i] {
				t.Errorf("unexpected settlement %s amount=%d", r.URL.Path, request.Actual)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	defer server.Close()
	prompt, completion := int64(1_000_000), int64(2_000_000)
	charges := agentservice.NewBilling(billing.NewClient(server.URL, "fixture-billing", 2*time.Second), billing.Config{
		Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 100, SafetyMultiplier: 1.2,
		CustomPromptPricePerMillion: &prompt, CustomCompletionPricePerMillion: &completion,
	}, rt.Scope.Log())
	state := &agentservice.BillingRunState{Platform: "fixture", ExternalID: "fixture-payer", TaskID: "chain", BillingActive: true}
	client := rt.models.client
	var provider core.LLMProvider = client.Dialogue(3 * time.Second)
	if mode == "wrapped provider" {
		provider = struct{ core.LLMProvider }{provider}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	prepare := func() (agentservice.PreparedCall, error) {
		t.Helper()
		adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
		request := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "hello"}}}
		callCtx := ctx
		if mode != "automatic snapshot" {
			snapshot := client.Snapshot(ctx)
			target, err := snapshot.Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{})
			must(err)
			request.Model = target.UpstreamModel
			callCtx = client.WithSnapshot(ctx, snapshot)
		}
		return charges.Prepare(callCtx, state, provider, request, "test turn")
	}
	chat := func(want string) {
		t.Helper()
		call, err := prepare()
		must(err)
		defer call.Cancel()
		out, err, commitErr := call.Chat(nil)
		must(err)
		must(commitErr)
		if out == nil || out.Message.Content != want {
			t.Fatalf("missing %s", want)
		}
	}
	chat("official-reply")
	old, err := prepare()
	must(err)
	must(graph.Disable(modelrouter.PluginID))
	modelFixtureDefinition(t, m, rt, graph, guest.server.URL, modelFixturePluginID)
	adapterWaitState(t, graph, "model-consumers", pluginlife.Active)
	if out, err, _ := old.Chat(nil); out != nil || !errors.Is(err, pluginlife.ErrRetired) || guest.calls.Load() != 0 || releases.Load() != 1 {
		t.Fatalf("stale request switched models: err=%v TS calls=%d releases=%d", err, guest.calls.Load(), releases.Load())
	}
	chat("ts-reply")
	var refusal *agentservice.InsufficientFunds
	if _, err := prepare(); !errors.As(err, &refusal) || refusal.BalanceMinor != 2 || guest.calls.Load() != 1 {
		t.Fatalf("insufficient funds: err=%v TS calls=%d", err, guest.calls.Load())
	}
	must(graph.Disable(modelFixturePluginID))
	must(graph.Enable(ctx, modelrouter.PluginID))
	chat("official-reply")
	if receipt := charges.UnreportedReceipt(ctx, state); receipt != billing.FormatReceipt(18, 4, 7, 682, false) || strings.Contains(receipt, "fixture-payer") {
		t.Fatalf("wrong receipt: %+v usage=%+v", state.Receipt(), state.Usage())
	}
	if requests, tokens := modelUsageTotals(t, rt); requests != 3 || tokens != 11 || state.Usage().TotalTokens != 11 || state.Receipt().IterationsBilled != 3 || reserves.Load() != 5 || commits.Load() != 3 || releases.Load() != 1 || balances.Load() != 1 || official.calls.Load() != 2 || guest.calls.Load() != 1 || rt.Engine != nil {
		t.Fatalf("requests=%d tokens=%d reserved=%d committed=%d released=%d", requests, tokens, reserves.Load(), commits.Load(), releases.Load())
	}
}
