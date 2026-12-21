package instance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestNativeBalancePublicServiceReplacement(t *testing.T) {
	m := testManager(t)
	var builtinCalls, alternativeCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		builtinCalls.Add(1)
		_, _ = w.Write([]byte(`{"balance":42}`))
	}))
	defer server.Close()
	id := create(t, m, "balance-service-replacement").ID
	cfg, _ := json.Marshal(balancequery.Config{
		Curl: "curl " + server.URL + " -H 'Authorization: Bearer {{API_KEY}}'", Keyless: true,
	})
	if err := m.instances[id].config.Update(balancequery.ConfigKey, string(cfg), false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	queryStatus, ok := graph.Status("balance-query")
	if !ok || queryStatus.State != pluginlife.Active || queryStatus.Generation == 0 {
		t.Fatalf("balance-query did not start from public service: %+v %t", queryStatus, ok)
	}
	balanceStatus, ok := graph.ServiceStatus(balanceServiceName)
	if !ok || balanceStatus.ProviderID != "balance" || balanceStatus.Generation == 0 ||
		!slices.Equal(balanceStatus.Operations, []string{balanceConfiguredOperation, balanceQueryOperation}) {
		t.Fatalf("builtin balance service status: %+v %t", balanceStatus, ok)
	}

	var observerHandle pluginlife.Service
	observer := pluginlife.Definition{
		ID: "fixture-balance-handle", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{balanceServiceName},
	}
	observer.Activate = func(_ context.Context, r *pluginlife.Run) error {
		observerHandle = r.ServiceByName(balanceServiceName)
		return nil
	}
	if err := graph.Register(t.Context(), observer, true); err != nil {
		t.Fatal(err)
	}
	if !observerHandle.Available() {
		t.Fatal("public balance handle unavailable")
	}
	oldHandle := observerHandle
	tool := rt.Engine.ToolRegistry[balancequery.ToolName]
	if tool == nil {
		t.Fatal("balance_query tool missing")
	}
	if got, err := tool.Execute("{}"); err != nil || got != `{"balance":42}` || builtinCalls.Load() != 1 {
		t.Fatalf("builtin balance result: %v %v calls=%d", got, err, builtinCalls.Load())
	}

	alternative := pluginlife.Definition{
		ID: "fixture-balance", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{balanceServiceName},
	}
	alternative.Activate = func(_ context.Context, r *pluginlife.Run) error {
		return r.ProvideService(balanceServiceName, map[string]pluginlife.Handler{
			balanceConfiguredOperation: func(context.Context, any) (any, error) { return true, nil },
			balanceQueryOperation: func(context.Context, any) (any, error) {
				alternativeCalls.Add(1)
				return `{"balance":777}`, nil
			},
		})
	}
	err := graph.Register(t.Context(), alternative, true)
	var conflict *pluginlife.ServiceConflict
	if !errors.Is(err, pluginlife.ErrConflict) || !errors.As(err, &conflict) ||
		conflict.Service != balanceServiceName || conflict.ProviderID != "balance" ||
		conflict.ProviderGeneration != balanceStatus.Generation || conflict.CandidateID != "fixture-balance" {
		t.Fatalf("replacement conflict: %v %+v", err, conflict)
	}
	if status, _ := graph.Status("balance-query"); status.State != pluginlife.Active {
		t.Fatalf("healthy balance-query disturbed: %+v", status)
	}
	if status, _ := graph.Status("balance"); status.State != pluginlife.Active {
		t.Fatalf("healthy balance provider disturbed: %+v", status)
	}

	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if status, _ := graph.Status("balance-query"); status.State != pluginlife.Waiting || !status.Enabled {
		t.Fatalf("balance-query did not suspend: %+v", status)
	}
	if _, ok := graph.ServiceStatus(balanceServiceName); ok {
		t.Fatal("disabled balance provider remained registered")
	}
	if oldHandle.Available() {
		t.Fatal("old provider handle survived disable")
	}
	if _, err := oldHandle.CallOperation(t.Context(), balanceQueryOperation, nil); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old provider handle after disable: %v", err)
	}

	if err := graph.Enable(t.Context(), "fixture-balance"); err != nil {
		t.Fatal(err)
	}
	alternativeStatus, ok := graph.ServiceStatus(balanceServiceName)
	if !ok || alternativeStatus.ProviderID != "fixture-balance" || alternativeStatus.Generation == 0 {
		t.Fatalf("alternative balance service status: %+v %t", alternativeStatus, ok)
	}
	freshQuery, _ := graph.Status("balance-query")
	if freshQuery.State != pluginlife.Active || freshQuery.Generation == queryStatus.Generation {
		t.Fatalf("balance-query did not recover on replacement: %+v", freshQuery)
	}
	if oldHandle.Available() {
		t.Fatal("old handle acquired replacement provider")
	}
	if _, err := oldHandle.CallOperation(t.Context(), balanceQueryOperation, nil); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old handle reached alternative: %v", err)
	}
	if alternativeCalls.Load() != 0 {
		t.Fatalf("old handle replayed against alternative: %d", alternativeCalls.Load())
	}
	if !observerHandle.Available() {
		t.Fatal("observer did not recover with alternative provider")
	}
	if value, err := observerHandle.CallOperation(t.Context(), balanceQueryOperation, nil); err != nil || value != `{"balance":777}` {
		t.Fatalf("alternative public call: %v %v", value, err)
	}
	if alternativeCalls.Load() != 1 {
		t.Fatalf("alternative call count: %d", alternativeCalls.Load())
	}
	current := rt.Engine.ToolRegistry[balancequery.ToolName]
	if current == nil {
		t.Fatal("balance_query tool missing after replacement")
	}
	if got, err := current.Execute("{}"); err != nil || got != `{"balance":777}` || builtinCalls.Load() != 1 || alternativeCalls.Load() != 2 {
		t.Fatalf("replacement balance tool result: %v %v builtin=%d alternative=%d", got, err, builtinCalls.Load(), alternativeCalls.Load())
	}

	// A bogus operation result from another implementation is an error value,
	// not a panic in the consumer contract.
	if err := graph.Disable("fixture-balance"); err != nil {
		t.Fatal(err)
	}
	bad := pluginlife.Definition{
		ID: "fixture-balance-bad", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{balanceServiceName},
	}
	bad.Activate = func(_ context.Context, r *pluginlife.Run) error {
		return r.ProvideService(balanceServiceName, map[string]pluginlife.Handler{
			balanceConfiguredOperation: func(context.Context, any) (any, error) { return true, nil },
			balanceQueryOperation:      func(context.Context, any) (any, error) { return 42, nil },
		})
	}
	if err := graph.Register(t.Context(), bad, true); err != nil {
		t.Fatal(err)
	}
	if status, _ := graph.Status("balance-query"); status.State != pluginlife.Active {
		t.Fatalf("balance-query did not recover with bad result provider: %+v", status)
	}
	badTool := rt.Engine.ToolRegistry[balancequery.ToolName]
	if badTool == nil {
		t.Fatal("balance_query tool missing with bad result provider")
	}
	if value, err := badTool.Execute("{}"); err == nil || value != "" {
		t.Fatalf("bad operation result accepted: %q %v", value, err)
	}
	if status, _ := graph.Status("fixture-balance-bad"); status.State != pluginlife.Active {
		t.Fatalf("bad result failed provider instead of returning error: %+v", status)
	}
}
