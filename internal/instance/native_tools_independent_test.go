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

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestPluginNativeToolsWithoutEngine(t *testing.T) {
	var hits atomic.Int32
	var revoked, revokeOnRequest atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revokeOnRequest.Load() {
			revoked.Store(true)
		}
		if r.URL.Path != "/balance" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		hits.Add(1)
		fmt.Fprint(w, `{"balance":42}`)
	}))
	defer server.Close()
	m := testManager(t)
	id := create(t, m, "native-tools").ID
	template := balancequery.Config{Curl: "curl " + server.URL + "/balance -H 'Authorization: Bearer {{API_KEY}}'", Keyless: true}
	if err := template.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg, err := json.Marshal(template)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.instances[id].config.Update(balancequery.ConfigKey, string(cfg), false); err != nil {
		t.Fatal(err)
	}
	// Populate the existing archives using the default distribution first.
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	old := m.instances[id].runtime
	run := llm.RunContext{InstanceID: id, SessionID: "fixture-session", Epoch: 1, ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
	readArgs := saveHistoryFixture(t, old.Engine, run)
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	type requestKey struct{}
	type actorKey struct{}
	type grantKey struct{}
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeNativeTools(b)
		b.assembly.foreground = func(ctx context.Context) (foregroundIdentity, bool) {
			identity := run
			if other, ok := ctx.Value(actorKey{}).(llm.RunContext); ok {
				identity = other
			}
			grant, _ := ctx.Value(grantKey{}).(*foregroundRequest)
			return foregroundIdentity{instance: b.instanceID, session: identity.SessionID, actor: identity.ActorUserID, platform: identity.ActorPlatform, epoch: identity.Epoch,
				request: grant,
			}, ctx.Value(requestKey{}) == b.Scope
		}
		return nil
	})
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt.Engine != nil || rt.Scope == old.Scope || rt.models != nil {
		t.Fatal("native tool plugins require neither an engine nor a model")
	}
	graph := rt.assembly.lifecycle
	for _, name := range []string{"balance", "balance-query", historyPluginID} {
		if status, ok := graph.Status(name); !ok || status.State != pluginlife.Active {
			t.Fatalf("%s: %+v", name, status)
		}
	}
	attach := func(ctx context.Context) context.Context {
		grant := &foregroundRequest{native: func(name string) bool {
			return !revoked.Load() && (name == balancequery.ToolName || name == searchHistory || name == readHistory)
		}}
		return context.WithValue(context.WithValue(ctx, requestKey{}, rt.Scope), grantKey{}, grant)
	}
	ctx := attach(rt.Scope.Context())
	for _, denied := range []context.Context{t.Context(), ctx, llm.WithRunContext(rt.Scope.Context(), run), llm.WithRunContext(attach(t.Context()), run)} {
		if _, s := rt.assembly.tools.Snapshot(denied, nil); len(s.Tools()) != 0 {
			t.Fatal("missing trusted turn exposed native tools")
		}
	}
	for _, change := range []func(*llm.RunContext){
		func(r *llm.RunContext) { r.InstanceID = "other" }, func(r *llm.RunContext) { r.ActorUserID = "other" },
		func(r *llm.RunContext) { r.SessionID = "other" }, func(r *llm.RunContext) { r.Epoch++ },
		func(r *llm.RunContext) { r.ActorPlatform = "other" }, func(r *llm.RunContext) { r.Mock = true },
		func(r *llm.RunContext) { r.Proactive = true }, func(r *llm.RunContext) { r.TempChat = &llm.TempChat{NoMemory: true} },
		func(r *llm.RunContext) { r.RouteScope.GroupID = "other" },
	} {
		other := run
		change(&other)
		if _, s := rt.assembly.tools.Snapshot(llm.WithRunContext(ctx, other), nil); len(s.Tools()) != 0 {
			t.Fatal("mismatched turn exposed native tools")
		}
	}
	t.Run("pin original turn", func(t *testing.T) {
		first, second := run, run
		lifetime, cancel := context.WithCancel(t.Context())
		defer cancel()
		first.Context = lifetime
		second.ActorUserID, second.SessionID = "fixture-other", "other-session"
		scope, ok := llm.ToolHistoryScope(second)
		if !ok {
			t.Fatal("missing second scope")
		}
		other := chathistory.Record{Scope: scope, ID: "second-history", MessageID: "second-message", Role: "user", Content: "synthetic-keyword second-marker", OccurredAt: time.Now(), DeliveryStatus: "received"}
		if err := rt.nativeTools.chat.Store.Save(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		original, snapshot := rt.assembly.tools.Snapshot(llm.WithRunContext(ctx, first), nil)
		invoke := func(s *toolruntime.Snapshot, current context.Context, name, args string) (core.ToolExecutionResult, error) {
			t.Helper()
			call, ok := s.Bind(core.ToolCall{ID: "fixture", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}})
			if !ok {
				t.Fatalf("missing %s", name)
			}
			return call.Execute(current)
		}
		deny := func(current context.Context, name, args string) {
			t.Helper()
			if out, err := invoke(snapshot, current, name, args); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
				t.Errorf("%s followed a replacement request: bytes=%d err=%v", name, len(out.Content), err)
			}
		}
		deny(llm.WithRunContext(original, first), searchHistory, searchArgs)
		deny(llm.WithRunContext(original, first), balancequery.ToolName, "{}")
		revoked.Store(true)
		regranted := context.WithValue(original, grantKey{}, &foregroundRequest{native: func(string) bool { return true }})
		deny(regranted, searchHistory, searchArgs)
		deny(regranted, balancequery.ToolName, "{}")
		revoked.Store(false)
		cancel()
		deny(original, searchHistory, searchArgs)
		deny(llm.WithRunContext(original, run), searchHistory, searchArgs)
		changed := llm.WithRunContext(context.WithValue(original, actorKey{}, second), second)
		deny(changed, searchHistory, searchArgs)
		deny(changed, balancequery.ToolName, "{}")
		if hits.Load() != 0 {
			t.Errorf("stale HTTP requests: %d", hits.Load())
		}
		fresh, next := rt.assembly.tools.Snapshot(changed, nil)
		if out, err := invoke(next, fresh, searchHistory, searchArgs); err != nil || !strings.Contains(out.Content, "second-marker") || strings.Contains(out.Content, "archive-marker") {
			t.Fatalf("new request did not read its own archive: %+v, %v", out, err)
		}
	})
	ctx = llm.WithRunContext(ctx, run)
	bind := func(name, args string) func() (core.ToolExecutionResult, error) {
		t.Helper()
		request, s := rt.assembly.tools.Snapshot(ctx, nil)
		call, ok := s.Bind(core.ToolCall{ID: "fixture-call", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}})
		if !ok {
			t.Fatalf("missing %s in %v", name, s.Tools())
		}
		return func() (core.ToolExecutionResult, error) { return call.Execute(request) }
	}
	unavailable := func(invoke func() (core.ToolExecutionResult, error)) {
		t.Helper()
		if out, err := invoke(); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
			t.Fatalf("stale call returned %+v, %v", out, err)
		}
	}
	check := func(name, args, want string) {
		t.Helper()
		out, err := bind(name, args)()
		if err != nil || !strings.Contains(out.Content, want) || strings.Contains(out.Content, "restricted-marker") {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
	}
	check(searchHistory, searchArgs, "archive-marker")
	check(readHistory, readArgs, "safe-marker")
	check(balancequery.ToolName, "{}", `{"balance":42}`)
	read := bind(readHistory, readArgs)
	revoked.Store(true)
	unavailable(read)
	revoked.Store(false)
	balance := bind(balancequery.ToolName, "{}")
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `["balance_query"]`, false); err != nil {
		t.Fatal(err)
	}
	unavailable(balance)
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	balance = bind(balancequery.ToolName, "{}")
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if status, _ := graph.Status("balance-query"); status.State != pluginlife.Waiting {
		t.Fatalf("no suspended consumer: %+v", status)
	}
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	unavailable(balance)
	check(balancequery.ToolName, "{}", `{"balance":42}`)
	if hits.Load() != 2 {
		t.Fatalf("unexpected HTTP side effects: %d", hits.Load())
	}
	revokeOnRequest.Store(true)
	unavailable(bind(balancequery.ToolName, "{}"))
	if !revoked.Load() || hits.Load() != 3 {
		t.Fatalf("in-flight revocation missed or replayed the query: %d", hits.Load())
	}
	revokeOnRequest.Store(false)
	revoked.Store(false)
	read = bind(readHistory, readArgs)
	if err := graph.Disable(historyPluginID); err != nil {
		t.Fatal(err)
	}
	unavailable(read)
	// Revoking readers must not shut down the per-instance recorder.
	recorder := rt.nativeTools.chat
	archive, ok := llm.ToolHistoryScope(run)
	message := chathistory.Record{Scope: archive, MessageID: "later", Role: "user", Content: "after-revocation", DeliveryStatus: "received"}
	if !ok || !recorder.Record(message) {
		t.Fatal("recorder rejected a private message while the reader was disabled")
	}
	flush, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := recorder.Flush(flush); err != nil {
		t.Fatal(err)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	if recorder.Record(message) {
		t.Fatal("retired recorder still admitted messages")
	}
	rt = m.instances[id].runtime
	if rt.Engine != nil {
		t.Fatal("restart constructed an engine")
	}
	if _, s := rt.assembly.tools.Snapshot(ctx, nil); len(s.Tools()) != 0 {
		t.Fatal("new generation accepted a retired request")
	}
	ctx = llm.WithRunContext(attach(rt.Scope.Context()), run)
	if _, s := rt.assembly.tools.Snapshot(ctx, nil); s.Has(searchHistory) || s.Has(readHistory) || !s.Has(balancequery.ToolName) {
		t.Fatalf("restart lost disabled intent: %v", s.Tools())
	}
	if err := rt.assembly.lifecycle.Enable(t.Context(), historyPluginID); err != nil {
		t.Fatal(err)
	}
	check(readHistory, readArgs, "safe-marker")
	check(searchHistory, `{"keywords":["after-revocation"]}`, "after-revocation")
	if err := rt.assembly.lifecycle.Remove(historyPluginID); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatalf("native plugin was removable: %v", err)
	}
}
