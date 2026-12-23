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
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestNativePluginBalanceDependency(t *testing.T) {
	m := testManager(t)
	var calls atomic.Int32
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("request not revoked")
			}
			return
		}
		_, _ = w.Write([]byte(`{"balance":42}`))
	}))
	defer server.Close()
	build := func(label string) *Runtime {
		id := create(t, m, label).ID
		cfg, _ := json.Marshal(balancequery.Config{Curl: "curl " + server.URL + " -H 'Authorization: Bearer {{API_KEY}}'", Keyless: true})
		if err := m.instances[id].config.Update(balancequery.ConfigKey, string(cfg), false); err != nil {
			t.Fatal(err)
		}
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		return m.instances[id].runtime
	}
	a, b := build("native-a"), build("native-b")
	advertised := func(rt *Runtime) bool {
		return slices.ContainsFunc(rt.Engine.ModelTools(), func(def core.Tool) bool { return def.Name == balancequery.ToolName })
	}
	graph := a.assembly.lifecycle
	old, _ := graph.Status("balance-query")
	if old.Source != pluginlife.Native || old.State != pluginlife.Active || !advertised(a) || !advertised(b) {
		t.Fatal("missing native registration", old)
	}
	tool := a.Engine.ToolRegistry[balancequery.ToolName]
	result := make(chan error, 1)
	go func() { _, err := tool.Execute("{}"); result <- err }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("no query")
	}
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil || calls.Load() != 1 || advertised(a) || !advertised(b) {
		t.Fatal("revocation leaked or replayed", err)
	}
	if status, _ := graph.Status("balance-query"); status.State != pluginlife.Waiting || !status.Enabled {
		t.Fatal(status)
	}
	if _, err := tool.Execute("{}"); err == nil || calls.Load() != 1 {
		t.Fatal("revoked management projection invoked service")
	}
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := graph.Status("balance-query"); fresh.Generation == old.Generation || !advertised(a) {
		t.Fatal(fresh)
	}
	if got, err := tool.Execute("{}"); err != nil || got != `{"balance":42}` || calls.Load() != 2 {
		t.Fatal(got, err, calls.Load())
	}
	if err := graph.Disable("balance-query"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), "balance"); err != nil || advertised(a) {
		t.Fatal("explicit disable was lost", err)
	}
	if err := graph.Remove("balance-query"); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatal("native uninstall", err)
	}
}

func TestNativePluginObservationRetirement(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "native-events").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := m.instances[id].runtime.assembly
	graph, bus := a.lifecycle, a.events
	entered, leave := make(chan struct{}), make(chan struct{})
	var delivered atomic.Int32
	d := pluginlife.Definition{ID: "listener", Version: "1", Source: pluginlife.Native, Requires: []pluginlife.Key{{Plugin: "balance", Name: "configured"}}}
	d.Activate = func(_ context.Context, r *pluginlife.Run) error {
		if runtimescope.FromContext(r.Context()) != nil {
			t.Error("generation inherited instance credentials")
		}
		return bus.SubscribePlugin(r, func(ctx context.Context, _ observation.Event) error {
			if runtimescope.FromContext(ctx) != nil {
				t.Error("observer inherited instance credentials")
			}
			if delivered.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				close(leave)
			}
			return nil
		})
	}
	if err := graph.Register(t.Context(), d, true); err != nil {
		t.Fatal(err)
	}
	run := bus.Publisher().StartRun()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no observer")
	}
	run.Sent()
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-leave:
	default:
		t.Fatal("callback still running")
	}
	run.Complete(false)
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Disable("listener"); err != nil || delivered.Load() != 1 {
		t.Fatal("replayed old delivery", delivered.Load(), err)
	}
}
