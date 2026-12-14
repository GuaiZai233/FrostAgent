package instance

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
)

func TestNativeMemoryGenerationAndIsolation(t *testing.T) {
	manager := testManager(t)
	a, b := create(t, manager, "memory-a"), create(t, manager, "memory-b")
	// Install the scripted dialogue provider before publishing either runtime.
	build := manager.buildRuntime
	manager.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		rt, err := build(m, item, config, enabled)
		if err != nil {
			return rt, err
		}
		label := "alpha"
		if item.id == b.ID {
			label = "beta"
		}
		rt.Engine.ModelRouter = nil
		rt.Engine.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
			if n == 1 {
				call := core.ToolCall{ID: "save", Type: "function", Function: core.ToolCallFunction{Name: "memory", Arguments: fmt.Sprintf(`{"action":"write","content":"probe-%s"}`, label)}}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}}}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			if n != 2 || last.Role != core.RoleTool || last.ToolCallID != "save" || !strings.HasPrefix(fmt.Sprint(last.Content), "记忆已写入\n(ref_id: ") {
				return nil, fmt.Errorf("unexpected memory receipt: %+v", last)
			}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
		}}
		return rt, nil
	}
	for _, info := range []Info{a, b} {
		if err := manager.Enable(info.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	run := llm.RunContext{Owner: "synthetic-user", OwnerType: memory.OwnerUser}
	check := func(id string) *Runtime {
		t.Helper()
		rt := manager.instances[id].runtime
		module := rt.assembly.services.memory.Module
		if rt.Engine.MemoryPolicy != module || module.Scope != rt.Scope || module.Reflections != rt.Engine.MemoryReflections || module.Writer != rt.Engine.GroupCompactor.MemoryWriter() {
			t.Fatal("mixed runtime generations")
		}
		count := 0
		for _, def := range rt.Engine.ModelTools() {
			if def.Name == "memory" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("native tool count: %d", count)
		}
		return rt
	}
	before, other := check(a.ID), check(b.ID)
	if before.Engine.MemoryPolicy == other.Engine.MemoryPolicy {
		t.Fatal("instances share a policy")
	}
	var wg sync.WaitGroup
	for _, rt := range []*Runtime{before, other} {
		wg.Go(func() {
			request := run
			request.InstanceID = rt.Engine.InstanceID
			request.SessionID = "private:synthetic-user"
			request.ActorPlatform, request.ActorUserID = "qq", request.Owner
			res := rt.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "save fixture"}}, request)
			if res.Error != nil || !res.MemoryWritten || res.Content != "done" {
				t.Errorf("%s: %+v", request.InstanceID, res)
			}
		})
	}
	wg.Wait()
	verify := func(rt *Runtime, want, exclude string) {
		t.Helper()
		prompt, err := rt.Engine.MemoryPolicy.Recall(rt.Scope.Context(), run.MemoryTurn(), "probe")
		if err != nil || !strings.Contains(prompt, want) || strings.Contains(prompt, exclude) {
			t.Fatalf("unexpected prompt: %q %v", prompt, err)
		}
		resp := rpc(t, manager, rt.Engine.InstanceID, "MemoryService/ListMemories", `{"owner":"synthetic-user"}`, false)
		if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), want) || strings.Contains(resp.Body.String(), exclude) {
			t.Fatalf("memory RPC: %d %s", resp.Code, resp.Body.String())
		}
	}
	verify(before, "probe-alpha", "probe-beta")
	verify(other, "probe-beta", "probe-alpha")
	resp := applySettingsDraft(manager, a.ID, `{"updates":[{"key":"AGENT_MAX_ITERATIONS","value":"60"}]}`)
	if resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}
	after := check(a.ID)
	if before.Engine.MemoryPolicy == after.Engine.MemoryPolicy || before.Scope.Context().Err() == nil || other.Scope.Context().Err() != nil {
		t.Fatal("old generation survived or unrelated instance stopped")
	}
	if _, started, err := before.Engine.MemoryReflections.Start(run.Owner); started || err == nil {
		t.Fatal("retired generation admitted reflection")
	}
	if err := after.Scope.Config.Update(llm.DisabledToolsKey, `["memory"]`, false); err != nil {
		t.Fatal(err)
	}
	for _, def := range after.Engine.ModelTools() {
		if def.Name == "memory" {
			t.Fatal("disabled memory tool still advertised")
		}
	}
	verify(after, "probe-alpha", "probe-beta")
	verify(other, "probe-beta", "probe-alpha")
}
