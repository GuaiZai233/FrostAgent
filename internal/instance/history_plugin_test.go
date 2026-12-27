package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

const (
	historyPluginID = "history-tools"
	searchHistory   = "search_chat_history"
	readHistory     = "read_tool_history"
	searchArgs      = `{"keywords":["synthetic-keyword"]}`
)

func historyCatalog(defs []core.Tool) (search, read bool) {
	for _, def := range defs {
		switch def.Name {
		case searchHistory:
			search = true
		case readHistory:
			read = true
		}
	}
	return
}

func requireHistoryCatalog(t *testing.T, engine *llm.Engine, want bool) {
	t.Helper()
	if search, read := historyCatalog(engine.ModelTools()); search != want || read != want {
		t.Fatalf("history tools search=%t read=%t, want both %t", search, read, want)
	}
	managed := engine.ManagedTools()
	for _, name := range []string{searchHistory, readHistory} {
		if !slices.ContainsFunc(managed, func(tool llm.ManagedTool) bool {
			return tool.Name == name && tool.Available == want && !tool.SubagentOnly
		}) {
			t.Fatalf("management availability for %s should be %t", name, want)
		}
	}
}

func saveHistoryFixture(t *testing.T, engine *llm.Engine, run llm.RunContext) string {
	t.Helper()
	scope, ok := llm.ToolHistoryScope(run)
	if !ok {
		t.Fatal("invalid test archive scope")
	}
	msg := chathistory.Record{Scope: scope, ID: "fixture-history", MessageID: "fixture-message", Role: "user", Content: "synthetic-keyword archive-marker", OccurredAt: time.Now(), DeliveryStatus: "received"}
	if err := engine.ChatHistory.Store.Save(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	record := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
		SourceMessageID: msg.MessageID, Tool: "fixture-tool", State: "complete", OccurredAt: time.Now(),
		Restricted: true, ResultRaw: "restricted-marker", ModelResultRaw: "safe-marker"}
	if err := engine.ToolHistory.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"read_target_ref_id":%q}`, record.RefID)
}

func TestNativeHistoryIntentAndArchives(t *testing.T) {
	const token = "synthetic-history-token"
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
	id := create(t, m, "history-source").ID
	other := create(t, m, "history-other").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	engine := m.instances[id].runtime.Engine
	requireHistoryCatalog(t, engine, true)
	view := engine.ToolRegistry[searchHistory].(tools.Tool)
	run := llm.RunContext{ActorUserID: "fixture-actor", ActorPlatform: "qq", SessionID: "fixture-session", RouteScope: modelrouter.Scope{Platform: "qq", GroupID: "fixture-group"}}
	ctx := llm.WithRunContext(t.Context(), run)
	toggle := func(id, action string, want bool) {
		t.Helper()
		resp, statuses := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"history-tools","action":"`+action+`"}`)
		if resp.Code != http.StatusOK {
			t.Fatalf("%s history: %d %s", action, resp.Code, resp.Body)
		}
		if s := nativeEntry(t, statuses, historyPluginID); !s.Installed || s.Enabled != want || s.Active != want {
			t.Fatalf("wrong history state: %+v", s)
		}
		requireHistoryCatalog(t, m.instances[id].runtime.Engine, want)
	}
	toggle(id, "disable", false)
	requireHistoryCatalog(t, m.instances[other].runtime.Engine, true)
	readArgs := saveHistoryFixture(t, engine, run)
	for name, args := range map[string]string{searchHistory: searchArgs, readHistory: readArgs} {
		tool := engine.ToolRegistry[name].(tools.Tool)
		if out, err := tool.ExecuteResult(ctx, args); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
			t.Fatalf("disabled management reference %s: %+v %v", name, out, err)
		}
		owner := toolruntime.ExtensionOwner{Instance: id, ID: "fixture-guest", Generation: 1}
		reg := toolruntime.ExtensionRegistration{Check: func(context.Context) error { return nil }, Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Parameters: map[string]any{"type": "object"}},
			Execute: func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{}, nil
			},
		}}
		if _, err := engine.PrepareExtension(owner, reg); !errors.Is(err, toolruntime.ErrInvalid) || !strings.Contains(err.Error(), "host-reserved") {
			t.Fatalf("extension could claim disabled name %s: %v", name, err)
		}
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	requireHistoryCatalog(t, m.instances[id].runtime.Engine, false)
	zip, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("history-restored", zip)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(restored.ID, true); err != nil {
		t.Fatal(err)
	}
	engine = m.instances[restored.ID].runtime.Engine
	requireHistoryCatalog(t, engine, false)
	toggle(restored.ID, "enable", true)
	if out, err := view.ExecuteContext(ctx, searchArgs); !errors.Is(err, toolruntime.ErrUnavailable) || out != "" {
		t.Fatalf("retired engine read history: %q, %v", out, err)
	}
	for name, args := range map[string]string{searchHistory: searchArgs, readHistory: readArgs} {
		tool := engine.ToolRegistry[name].(tools.Tool)
		want := map[string]string{searchHistory: "archive-marker", readHistory: "safe-marker"}[name]
		for _, scope := range []llm.RunContext{run, {ActorPlatform: "qq", ActorUserID: run.ActorUserID},
			{ActorPlatform: "qq", ActorUserID: run.ActorUserID, RouteScope: run.RouteScope, Mock: true},
			{ActorPlatform: "other", ActorUserID: run.ActorUserID, RouteScope: run.RouteScope}} {
			out, err := tool.ExecuteContext(llm.WithRunContext(t.Context(), scope), args)
			allowed := !scope.Mock && scope.RouteScope.GroupID != "" && scope.ActorPlatform == "qq"
			if err != nil || strings.Contains(out, "restricted-marker") || strings.Contains(out, want) != allowed {
				t.Fatalf("%s allowed=%t: %q %v", name, allowed, out, err)
			}
		}
	}
	requireHistoryCatalog(t, m.instances[id].runtime.Engine, false)
	liveView := engine.ToolRegistry[readHistory].(tools.Tool)
	m.Close()
	if out, err := liveView.ExecuteContext(ctx, readArgs); !errors.Is(err, toolruntime.ErrUnavailable) || out != "" {
		t.Fatalf("closed engine retained a live reader: %q, %v", out, err)
	}
	host := openHostOnly(t, m.root)
	if _, found := nativeInstanceGraph(t, host, id).Status(historyPluginID); found {
		t.Fatal("host-only distribution registered history readers")
	}
	if err := host.PurgePluginData(id, historyPluginID); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("missing protected owner: %v", err)
	}
}

func TestNativeHistoryRequestGeneration(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "history-request").ID
	item := m.instances[id]
	rt, err := buildRuntime(candidateHost(m, item, item.config, true), configureLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	e, graph := rt.Engine, rt.assembly.lifecycle
	e.ModelRouter = nil
	run := llm.RunContext{ActorUserID: "fixture-actor", ActorPlatform: "qq", SessionID: "fixture-session", InstanceID: id}
	readArgs := saveHistoryFixture(t, e, run)
	initial, _ := graph.Status(historyPluginID)
	candidate, err := graph.Prepare(t.Context(), historyPluginID, initial.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	requireHistoryCatalog(t, e, true)
	if status, _ := graph.Status(historyPluginID); status.State != pluginlife.Active || status.Generation != initial.Generation {
		t.Fatal("aborted candidate changed the live generation")
	}
	call := func(id, name, args string) core.ToolCall {
		return core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}
	}
	e.Provider = &stepSecurityLLMProvider{onCall: func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		search, read := historyCatalog(req.Tools)
		if !search || !read {
			return nil, fmt.Errorf("incomplete catalog at round %d", round)
		}
		reply := core.ChatMessage{Role: core.RoleAssistant}
		last := req.Messages[len(req.Messages)-1]
		body := fmt.Sprint(last.Content)
		switch round {
		case 1:
			next, err := graph.Prepare(t.Context(), historyPluginID, initial.Generation)
			if err != nil {
				return nil, err
			}
			if err := next.Commit(t.Context()); err != nil {
				return nil, err
			}
			reply.ToolCalls = []core.ToolCall{call("old", searchHistory, searchArgs)}
		case 2:
			if last.ToolCallID != "old" || strings.Contains(body, "archive-marker") {
				return nil, fmt.Errorf("old snapshot reached its successor: %s", body)
			}
			if err := graph.Disable(historyPluginID); err != nil {
				return nil, err
			}
			if err := graph.Enable(t.Context(), historyPluginID); err != nil {
				return nil, err
			}
			reply.ToolCalls = []core.ToolCall{call("revoked", readHistory, readArgs)}
		case 3:
			if last.ToolCallID != "revoked" || strings.Contains(body, "safe-marker") || strings.Contains(body, "restricted-marker") {
				return nil, fmt.Errorf("revoked snapshot read the archive: %s", body)
			}
			reply.ToolCalls = []core.ToolCall{call("fresh", readHistory, readArgs)}
		case 4:
			if last.ToolCallID != "fresh" || !strings.Contains(body, "safe-marker") || strings.Contains(body, "restricted-marker") {
				return nil, fmt.Errorf("incorrect model projection: %s", body)
			}
			reply.Content = "done"
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
		return &core.ChatResponse{Message: reply}, nil
	}}
	messages := []llm.ChatMessage{{Role: "user", Content: "fixture"}}
	if result := e.RunMessagesWithContext(messages, run); result.Error != nil || result.Content != "done" {
		t.Fatalf("request generation: %+v", result)
	}
	if err := item.config.Update(llm.DisabledToolsKey, `["read_tool_history"]`, false); err != nil {
		t.Fatal(err)
	}
	if err := graph.Disable(historyPluginID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), historyPluginID); err != nil {
		t.Fatal(err)
	}
	if search, read := historyCatalog(e.ModelTools()); !search || read {
		t.Fatal("legacy per-tool switch was lost after reactivation")
	}
	view := e.ToolRegistry[readHistory].(tools.Tool)
	assertDenied := func(run llm.RunContext) {
		t.Helper()
		if out, err := view.ExecuteContext(llm.WithRunContext(t.Context(), run), readArgs); !errors.Is(err, toolruntime.ErrUnavailable) || out != "" {
			t.Errorf("management reference bypassed request restrictions: %q %v", out, err)
		}
	}
	assertDenied(run)
	if err := item.config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	foreign := run
	foreign.InstanceID = "fixture-other-instance"
	assertDenied(foreign)
	run.TempChat = &llm.TempChat{NoMemory: true}
	assertDenied(run)
	e.Provider = &stepSecurityLLMProvider{onCall: func(_ int, req core.ChatRequest) (*core.ChatResponse, error) {
		if search, read := historyCatalog(req.Tools); search || read {
			return nil, errors.New("memory-free chat gained an archive reader")
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "temporary"}}, nil
	}}
	if result := e.RunMessagesWithContext(messages, run); result.Error != nil || result.Content != "temporary" {
		t.Fatalf("temporary chat: %+v", result)
	}
}

func TestNativeHistoryConcurrentCatalog(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "history-concurrent").ID
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	var readers sync.WaitGroup
	stop := make(chan struct{})
	defer func() { close(stop); readers.Wait() }()
	for range 2 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if search, read := historyCatalog(rt.Engine.ModelTools()); search != read {
					t.Error("partial history catalog")
					return
				}
			}
		})
	}
	for range 12 {
		status, _ := graph.Status(historyPluginID)
		candidate, err := graph.Prepare(t.Context(), historyPluginID, status.Generation)
		if err != nil {
			t.Fatal(err)
		}
		if err := candidate.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := graph.Disable(historyPluginID); err != nil {
			t.Fatal(err)
		}
		if err := graph.Enable(t.Context(), historyPluginID); err != nil {
			t.Fatal(err)
		}
	}
}
