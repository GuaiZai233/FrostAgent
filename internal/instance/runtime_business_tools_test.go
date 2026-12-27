package instance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func TestNativeBusinessToolsRequestRevocation(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "fixture-business").ID
	item := m.instances[id]
	const body = `{"messages":[{"type":"text","text":"fixture-payload"}]}`
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/balance" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	cfg, _ := json.Marshal(balancequery.Config{Curl: "curl " + server.URL + "/balance -H 'Authorization: Bearer {{API_KEY}}'", Keyless: true})
	for key, value := range map[string]string{balancequery.ConfigKey: string(cfg), "ACTIONSCAT_ENDPOINT": server.URL, "ACTIONSCAT_ENABLED": "true"} {
		if err := item.config.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := buildRuntime(candidateHost(m, item, item.config, true), configureLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	e := rt.Engine
	e.ModelRouter = nil
	names := []string{"actionscat", "balance_query", "get_frostagent_info", "read_tool_history", "search_chat_history"}
	for _, name := range names {
		if e.ToolRegistry[name] == nil || e.SubagentTools[name] != nil {
			t.Fatalf("incorrect registration for %s", name)
		}
	}
	call := func(id, name, args string) core.ToolCall {
		return core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}
	}
	e.Provider = &stepSecurityLLMProvider{onCall: func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		var got []string
		for _, def := range req.Tools {
			if strings.HasPrefix(def.Name, "actionscat_") || slices.Contains(names, def.Name) {
				got = append(got, def.Name)
			}
		}
		reply := core.ChatMessage{Role: core.RoleAssistant}
		switch round {
		case 1:
			if !slices.Equal(got, names) {
				return nil, fmt.Errorf("initial tools %v", got)
			}
			if err := item.config.Update(llm.DisabledToolsKey, `["actionscat_list_actions","balance_query"]`, false); err != nil {
				return nil, err
			}
			reply.ToolCalls = []core.ToolCall{call("stale-route", "actionscat", `{"action":"list_actions"}`), call("stale-balance", "balance_query", `{}`)}
		case 2:
			if requests.Load() != 0 || !slices.Equal(got, []string{"actionscat", "get_frostagent_info", "read_tool_history", "search_chat_history"}) {
				return nil, fmt.Errorf("revoked request reached backend or stale catalog %v", got)
			}
			if err := item.config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
				return nil, err
			}
			reply.ToolCalls = []core.ToolCall{call("discover", "actionscat", `{"action":"discover"}`)}
		case 3:
			if !slices.Equal(got, names) || !strings.Contains(fmt.Sprint(req.Messages[len(req.Messages)-1].Content), `"list_actions"`) {
				return nil, fmt.Errorf("switches did not recover %v", got)
			}
			reply.ToolCalls = []core.ToolCall{call("balance", "balance_query", `{}`)}
		case 4:
			last := req.Messages[len(req.Messages)-1]
			if last.ToolCallID != "balance" || !strings.HasPrefix(fmt.Sprint(last.Content), body+"\n(ref_id: ") {
				return nil, fmt.Errorf("plain result changed: %+v", last)
			}
			reply.Content = "fixture-done"
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
		return &core.ChatResponse{Message: reply}, nil
	}}
	run := llm.RunContext{ActorPlatform: "fixture", ActorUserID: "fixture-user", SessionID: "fixture-session"}
	result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
	if result.Error != nil || result.Content != "fixture-done" || requests.Load() != 1 {
		t.Fatalf("result %+v, requests %d", result, requests.Load())
	}
	rows, err := e.ToolHistory.Export(t.Context())
	if err != nil || !slices.ContainsFunc(rows, func(r toolhistory.Record) bool {
		return r.Tool == "balance_query" && r.State == "complete" && r.ResultRaw == body
	}) {
		t.Fatalf("missing original balance response: %+v, %v", rows, err)
	}
	if !slices.ContainsFunc(rows, func(r toolhistory.Record) bool {
		return r.Tool == "actionscat" && r.State == "complete" && r.Restricted &&
			strings.Contains(r.Error, `"list_actions" 已被管理员禁用`) && !strings.Contains(r.ModelResultRaw, r.Error)
	}) {
		t.Fatalf("missing restricted legacy switch diagnosis: %+v", rows)
	}
	for _, enabled := range []bool{false, true} {
		if err := item.config.Update("ACTIONSCAT_ENABLED", fmt.Sprint(enabled), false); err != nil {
			t.Fatal(err)
		}
		features, err := e.ToolRegistry[tools.FrostAgentInfoToolName].Execute(`{"section":"features"}`)
		want := fmt.Sprintf(`{"name":"actionscat","available":%t}`, enabled)
		if err != nil || !strings.Contains(features, want) || e.ToolRegistry["actionscat"].(tools.Tool).IsEnabled() != enabled {
			t.Fatalf("ActionsCat availability drifted: %s, %v", features, err)
		}
	}
}

func TestNativeBusinessToolsGenerationIsolation(t *testing.T) {
	m := testManager(t)
	a, b := create(t, m, "fixture-a"), create(t, m, "fixture-b")
	for _, id := range []string{a.ID, b.ID} {
		config := m.instances[id].config
		if err := config.Update("ACTIONSCAT_ENDPOINT", "https://fixture.invalid", false); err != nil {
			t.Fatal(err)
		}
		if err := config.Update("ACTIONSCAT_ENABLED", fmt.Sprint(id == a.ID), false); err != nil {
			t.Fatal(err)
		}
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
	}
	first, other := m.instances[a.ID].runtime, m.instances[b.ID].runtime
	run := llm.RunContext{ActorPlatform: "qq", ActorUserID: "fixture-user", SessionID: "fixture-session"}
	scope, _ := llm.ToolHistoryScope(run)
	msg := chathistory.Record{Scope: scope, ID: "fixture-chat", MessageID: "fixture-message", Role: "user", Content: "fixture-needle", OccurredAt: time.Now(), DeliveryStatus: "received"}
	if err := first.Engine.ChatHistory.Store.Save(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	record := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
		SourceMessageID: msg.MessageID, Tool: "fixture-tool", State: "complete", OccurredAt: time.Now(),
		Restricted: true, ResultRaw: "fixture-private", ModelResultRaw: "fixture-visible"}
	if err := first.Engine.ToolHistory.Save(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	invoke := func(rt *Runtime, run llm.RunContext, name, args string) string {
		t.Helper()
		out, err := rt.Engine.ToolRegistry[name].(tools.Tool).ExecuteContext(llm.WithRunContext(t.Context(), run), args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	verify := func(rt *Runtime) {
		t.Helper()
		for _, current := range []*Runtime{rt, other} {
			chat := invoke(current, run, "search_chat_history", `{"keywords":["fixture-needle"]}`)
			read := invoke(current, run, "read_tool_history", fmt.Sprintf(`{"read_target_ref_id":%q}`, record.RefID))
			if strings.Contains(chat, record.RefID) != (current == rt) || strings.Contains(read, "fixture-visible") != (current == rt) || strings.Contains(read, "fixture-private") {
				t.Fatalf("wrong archive scope or projection: %s, %s", chat, read)
			}
		}
		if !rt.Engine.ToolRegistry["actionscat"].(tools.Tool).IsEnabled() || other.Engine.ToolRegistry["actionscat"].(tools.Tool).IsEnabled() {
			t.Fatal("ActionsCat availability crossed instance boundaries")
		}
	}
	verify(first)
	if err := first.Scope.Config.Update("BOT_NAME", "fixture-live", false); err != nil {
		t.Fatal(err)
	}
	if got := invoke(first, run, "get_frostagent_info", `{"section":"overview"}`); !strings.Contains(got, "fixture-live") {
		t.Fatalf("hot setting missing from overview %s", got)
	}
	resp := applySettingsDraft(m, a.ID, `{"updates":[{"key":"BOT_NAME","value":"fixture-replaced"},{"key":"AGENT_MAX_ITERATIONS","value":"60"}]}`)
	if resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}
	next := m.instances[a.ID].runtime
	if first.Scope.Context().Err() == nil || first.Engine == next.Engine {
		t.Fatal("reload retained retired services")
	}
	verify(next)
	if err := next.Scope.Config.Update("ACTIONSCAT_ENABLED", "false", false); err != nil {
		t.Fatal(err)
	}
	if next.Engine.ToolRegistry["actionscat"].(tools.Tool).IsEnabled() || !first.Engine.ToolRegistry["actionscat"].(tools.Tool).IsEnabled() {
		t.Fatal("ActionsCat tools read configuration from the wrong generation")
	}
	if got := invoke(next, run, "get_frostagent_info", `{"section":"overview"}`); !strings.Contains(got, "fixture-replaced") {
		t.Fatalf("stale overview %s", got)
	}
	run.TempChat = &llm.TempChat{NoPersonality: true}
	if got := invoke(next, run, "get_frostagent_info", `{"section":"overview"}`); strings.Contains(got, "bot_name") || strings.Contains(got, "aliases") {
		t.Fatalf("temporary chat identity leak %s", got)
	}
}
