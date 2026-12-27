package instance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestNativeSkillsGenerationAndIsolation(t *testing.T) {
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": "fixture-control"})
	build := func(id string) *Runtime {
		t.Helper()
		item := m.instances[id]
		rt, err := buildRuntime(candidateHost(m, item, item.config, true), configureLegacy)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(rt.Stop)
		policy, ok := rt.Engine.SkillPolicy.(*skills.Module)
		if !ok || policy == nil || policy.Store == nil || rt.Engine.Skills != nil {
			t.Fatal("engine did not bind the runtime's native policy")
		}
		rt.Engine.ModelRouter = nil
		return rt
	}
	a, b := create(t, m, "skills-a"), create(t, m, "skills-b")
	first, other := build(a.ID), build(b.ID)
	for rt, label := range map[*Runtime]string{first: "alpha", other: "beta"} {
		pkg, err := skills.ParsePackage(map[string][]byte{
			"SKILL.md": []byte("---\nname: probe\ndescription: fixture\n---\nINSTRUCTIONS-" + label + " $ARGUMENTS"),
			"ref.txt":  []byte("RESOURCE-" + label),
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Engine.SkillPolicy.(*skills.Module).Store.ImportPackages([]skills.Package{pkg}); err != nil {
			t.Fatal(err)
		}
	}
	toggle := func(rt *Runtime, enabled bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/skills/items/probe", strings.NewReader(fmt.Sprintf(`{"enabled":%t}`, enabled)))
		req.Header.Set("Authorization", "Bearer fixture-control")
		rec := httptest.NewRecorder()
		rt.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("toggle: %d %s", rec.Code, rec.Body.String())
		}
	}
	const id = "private:fixture"
	run := func(rt *Runtime, input string) {
		t.Helper()
		session := rt.Engine.SessionManager.GetOrCreate(id)
		request := llm.RunContext{SessionID: id, Epoch: session.Epoch(), InstanceID: rt.Engine.InstanceID, ActorPlatform: "fixture", ActorUserID: "fixture"}
		request.MemorySource.Content = input
		result := rt.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: input}}, request)
		if result.Error != nil || result.Content != "done" {
			t.Fatalf("native dialogue: %+v", result)
		}
	}
	check := func(rt *Runtime, label string) {
		t.Helper()
		toggle(rt, true)
		rt.Engine.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
			counts := map[string]int{}
			for _, tool := range req.Tools {
				counts[tool.Name]++
			}
			for _, name := range []string{"load_skill", "read_skill_resource", "run_skill"} {
				if counts[name] != 1 {
					return nil, fmt.Errorf("unexpected %s count: %d", name, counts[name])
				}
			}
			prompt := fmt.Sprint(req.Messages)
			if strings.Count(prompt, skills.ContextPrefix) != 1 || !strings.Contains(prompt, `"name":"probe"`) || strings.Contains(prompt, "INSTRUCTIONS-"+label) != (n > 1) {
				return nil, fmt.Errorf("unexpected skill prompt at step %d: %s", n, prompt)
			}
			if n == 3 {
				last := req.Messages[len(req.Messages)-1]
				if last.Role != core.RoleTool || !strings.HasPrefix(fmt.Sprint(last.Content), "RESOURCE-"+label) {
					return nil, fmt.Errorf("wrong instance resource: %+v", last)
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
			}
			name := "load_skill"
			if n == 2 {
				name = "read_skill_resource"
			}
			call := core.ToolCall{ID: name, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: `{"name":"probe","path":"ref.txt"}`}}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}}}, nil
		}}
		run(rt, "ordinary")
	}
	check(first, "alpha")
	check(other, "beta")
	toggle(first, false)
	replacement := build(a.ID)
	first.Stop()
	if first.Engine.SkillPolicy == replacement.Engine.SkillPolicy || other.Engine.SkillPolicy == replacement.Engine.SkillPolicy || other.Scope.Context().Err() != nil {
		t.Fatal("generation replacement crossed instance boundaries")
	}
	if err := replacement.Scope.Config.Update(llm.DisabledToolsKey, `["load_skill"]`, false); err != nil {
		t.Fatal(err)
	}
	replacement.Engine.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		for _, tool := range req.Tools {
			if tool.Name == "load_skill" {
				return nil, fmt.Errorf("disabled tool visible")
			}
		}
		prompt := fmt.Sprint(req.Messages)
		if (n == 1 && (strings.Contains(prompt, `"name":"probe"`) || strings.Contains(prompt, "INSTRUCTIONS-alpha"))) || (n == 2 && !strings.Contains(prompt, "INSTRUCTIONS-alpha manual")) {
			return nil, fmt.Errorf("disabled package or manual invocation mismatch: %s", prompt)
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
	}}
	run(replacement, "ordinary")
	toggle(replacement, true)
	run(replacement, "/probe manual")
	if _, err := other.Engine.SkillPolicy.(*skills.Module).Store.Enabled("probe"); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSkillsSpecialTurns(t *testing.T) {
	m := testManager(t)
	item := m.instances[create(t, m, "skills-turns").ID]
	rt, err := buildRuntime(candidateHost(m, item, item.config, true), configureLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	rt.Engine.ModelRouter = nil
	pkg, err := skills.ParsePackage(map[string][]byte{"SKILL.md": []byte("---\nname: probe\ndescription: fixture\n---\nPROBE-BODY $ARGUMENTS")}, "")
	if err != nil {
		t.Fatal(err)
	}
	pkg.Info.Enabled = true
	if err := rt.Engine.SkillPolicy.(*skills.Module).Store.ImportPackages([]skills.Package{pkg}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                                   string
		mock, temporary, completion, proactive bool
	}{
		{name: "mock", mock: true},
		{name: "temporary", temporary: true},
		{name: "completion", completion: true},
		{name: "proactive", proactive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "group:fixture"
			if tc.mock {
				id = "mock:fixture:" + id
			}
			session := rt.Engine.SessionManager.GetOrCreate(id)
			if err := session.ActivateSkill("probe", pkg.Info.Revision, "shared", session.Epoch()); err != nil {
				t.Fatal(err)
			}
			run := llm.RunContext{SessionID: id, Epoch: session.Epoch(), InstanceID: item.id, ActorPlatform: "fixture", ActorUserID: "fixture", Mock: tc.mock, Proactive: tc.proactive}
			run.MemorySource.Content = "/probe current"
			messages := []llm.ChatMessage{{Role: "user", Content: "wrapped"}}
			if tc.temporary || tc.completion {
				run.Turn = session.ReserveSubagentCompletionTurn(t.Context(), tc.name, run.Epoch)
				if tc.temporary {
					run.TempChat = &llm.TempChat{NoMemory: true, NoPersonality: true}
				}
			} else {
				run.Turn = session.ReserveSequenceTurn(tc.name, true, tc.proactive)
			}
			defer run.Turn.Done()
			run.Turn.Wait()
			if !tc.temporary && !tc.completion {
				messages, _, _ = session.PrepareTurnMessages(run.Turn, "ordinary", "wrapped", nil)
			}
			provider := &stepSecurityLLMProvider{onCall: func(_ int, req core.ChatRequest) (*core.ChatResponse, error) {
				prompt := fmt.Sprint(req.Messages)
				if !strings.Contains(prompt, `"name":"probe"`) || strings.Contains(prompt, "PROBE-BODY shared") || strings.Contains(prompt, "PROBE-BODY current") != (tc.mock || tc.proactive) {
					return nil, fmt.Errorf("unexpected activation: %s", prompt)
				}
				count := 0
				for _, tool := range req.Tools {
					if tool.Name == "load_skill" || tool.Name == "read_skill_resource" || tool.Name == "run_skill" {
						count++
					}
				}
				if (tc.proactive && count != 0) || (!tc.proactive && count != 3) {
					return nil, fmt.Errorf("unexpected skills tool count: %d", count)
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
			}}
			rt.Engine.Provider = provider
			if result := rt.Engine.RunMessagesWithContext(messages, run); result.Error != nil || provider.CallCount() == 0 {
				t.Fatalf("special turn: %+v", result)
			}
		})
	}
}

func TestSkillsZIPRestore(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			config := storage.Config{Backend: backend}
			if backend == storage.Postgres {
				config.DSN = os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
				if config.DSN == "" {
					t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
				}
			}
			root := t.TempDir()
			db, err := storage.OpenWithConfig(context.Background(), root, config)
			if err != nil {
				t.Fatal(err)
			}
			manager, err := NewDatabaseWithDB(root, db)
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			defer manager.Close()
			source, err := manager.Create("Skills Source")
			if err != nil || source.Error != "" {
				t.Fatalf("create source: %v %+v", err, source)
			}
			pkg, err := skills.ParsePackage(map[string][]byte{
				"SKILL.md":          []byte("---\nname: portable\ndescription: Portable test\n---\nExecute scripts/task.py"),
				"scripts/task.py":   []byte("#!/usr/bin/env python3\nprint('synthetic')"),
				"assets/binary.bin": {0, 1, 255},
			}, "", "scripts/task.py")
			if err != nil {
				t.Fatal(err)
			}
			pkg.Info.Enabled = true
			if err := skills.NewStore(db, source.ID).ImportPackages([]skills.Package{pkg}); err != nil {
				t.Fatal(err)
			}
			archive, err := manager.InstanceZIP(source.ID)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := manager.RestoreInstanceZIP("Skills Restored", archive)
			if err != nil {
				t.Fatal(err)
			}
			if restored.Enabled {
				t.Fatal("restored instance enabled")
			}
			actual, err := skills.NewStore(db, restored.ID).Enabled("portable")
			if err != nil || string(actual.Files["scripts/task.py"]) != "#!/usr/bin/env python3\nprint('synthetic')" || len(actual.Files["assets/binary.bin"]) != 3 || len(actual.Executables) != 1 || actual.Executables[0] != "scripts/task.py" || actual.Info.Revision != pkg.Info.Revision {
				t.Fatalf("skill resources not restored: %v", err)
			}
			if err := skills.NewStore(db, restored.ID).Delete("portable"); err != nil {
				t.Fatal(err)
			}
			if _, err := skills.NewStore(db, source.ID).Enabled("portable"); err != nil {
				t.Fatal("restored store affected source")
			}
		})
	}
}
