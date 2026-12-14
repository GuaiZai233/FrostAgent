package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func TestNativeSkillToolSessionAndSandbox(t *testing.T) {
	db, err := storage.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL.Exec("INSERT INTO instances(id,name,created_at) VALUES ('fixture','Fixture','now')"); err != nil {
		t.Fatal(err)
	}
	module := &skills.Module{Store: skills.NewStore(db, "fixture")}
	pkg, err := skills.ParsePackage(map[string][]byte{
		"SKILL.md": []byte("---\nname: probe\ndescription: Testing\n---\nInstructions"),
		"large":    make([]byte, skills.MaxResourceBytes+1),
		"binary":   {0xff},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	pkg.Info.Enabled = true
	if err := module.Store.ImportPackages([]skills.Package{pkg}); err != nil {
		t.Fatal(err)
	}
	const id, cwd = "group:fixture", "/sandbox/frostagent-skill-Fixture"
	manager := llm.NewSessionManager()
	session := manager.GetOrCreate(id)
	turn := session.ReserveSubagentCompletionTurn(t.Context(), "tempchat:fixture", session.Epoch())
	defer turn.Done()
	turn.Wait()
	run := llm.RunContext{SessionID: id, Epoch: turn.Epoch(), SkillState: turn.SkillSession(), TempChat: &llm.TempChat{}}
	ctx := llm.WithRunContext(t.Context(), run)
	backend := &fakeSandboxBackend{execFunc: func(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if req.SessionID != id || req.Timeout <= 0 || req.Timeout > 30*time.Second {
			t.Fatalf("untrusted sandbox request: %+v", req)
		}
		code := 0
		result := sandbox.ExecResult{ExitCode: &code}
		switch {
		case strings.HasPrefix(req.Command, "mktemp "):
			result.Stdout = cwd
		case req.Cwd != cwd:
			t.Fatalf("unexpected working directory: %s", req.Cwd)
		case strings.HasSuffix(req.Command, "; fixture-script"):
			code = 7
			result.Stdout, result.Stderr = strings.Repeat("&", 30000), "fixture-error"
		}
		return result, nil
	}}
	toolset := tools.NativeSkillTools(module, backend, manager)
	const input = `{"name":"probe","command":"fixture-script","session_id":"forged"}`
	if _, err := toolset[0].ExecuteContext(ctx, input); err != nil {
		t.Fatal(err)
	}
	if session.HasActiveSkill("probe", pkg.Info.Revision) || !turn.SkillSession().HasActiveSkill("probe", pkg.Info.Revision) {
		t.Fatal("temporary activation escaped its turn")
	}
	for _, path := range []string{"large", "binary"} {
		if _, err := toolset[1].ExecuteContext(ctx, `{"name":"probe","path":"`+path+`"}`); err == nil || !strings.Contains(err.Error(), "48 KiB") {
			t.Fatalf("resource %s accepted: %v", path, err)
		}
	}
	text, err := toolset[2].ExecuteContext(ctx, input)
	var output struct {
		tools.CommandToolOutput
		Cwd string `json:"cwd"`
	}
	if err != nil || json.Unmarshal([]byte(text), &output) != nil || output.Cwd != cwd || output.ExitCode == nil || *output.ExitCode != 7 || !output.FrostAgentStdoutTruncated || output.Stderr != "fixture-error" {
		t.Fatalf("lost sandbox result: %+v %v", output, err)
	}
	calls := len(backend.getCalls())
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := toolset[2].ExecuteContext(canceled, input); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled run: %v", err)
	}
	if err := session.ResetSession(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := toolset[2].ExecuteContext(ctx, input); err == nil || !strings.Contains(err.Error(), "会话已重置") || len(backend.getCalls()) != calls {
		t.Fatalf("canceled or stale epoch reached sandbox: %v", err)
	}
}

func TestSkillToolsLoadResourceAndRejectDisabledOrManualOnly(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL.Exec("INSERT INTO instances(id,name,created_at) VALUES ('synthetic-instance','Synthetic','now')"); err != nil {
		t.Fatal(err)
	}
	store := skills.NewStore(db, "synthetic-instance")
	pkg, err := skills.ParsePackage(map[string][]byte{"SKILL.md": []byte("---\nname: tool-test\ndescription: Tool testing\n---\nRead references/test.md"), "references/test.md": []byte("synthetic reference")}, "")
	if err != nil {
		t.Fatal(err)
	}
	pkg.Info.Enabled = true
	if err := store.ImportPackages([]skills.Package{pkg}); err != nil {
		t.Fatal(err)
	}
	manager := llm.NewSessionManager()
	manager.GetOrCreate("synthetic-session")
	toolset := tools.SkillTools(store, nil, manager)
	ctx := llm.WithRunContext(context.Background(), llm.RunContext{SessionID: "synthetic-session"})
	for input, diagnostic := range map[string]string{
		`{"name":5}`:         "Go struct field .name of type string",
		`{"path":true}`:      "Go struct field .path of type string",
		`{"timeout":"slow"}`: "Go struct field .timeout of type int",
		`[]`:                 "Go value of type struct { Name string",
	} {
		if _, err := toolset[0].ExecuteContext(ctx, input); err == nil || !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("changed JSON diagnostic for %s: %v", input, err)
		}
	}
	if _, err := toolset[1].ExecuteContext(ctx, `{"name":"tool-test","path":"references/test.md"}`); err == nil {
		t.Fatal("unloaded resource readable")
	}
	if _, err := toolset[0].ExecuteContext(ctx, `{"name":"tool-test"}`); err != nil {
		t.Fatal(err)
	}
	if text, err := toolset[1].ExecuteContext(ctx, `{"name":"tool-test","path":"references/test.md"}`); err != nil || text != "synthetic reference" {
		t.Fatalf("resource result %q: %v", text, err)
	}
	if _, err := toolset[1].ExecuteContext(ctx, `{"name":"tool-test","path":"../escape"}`); err == nil {
		t.Fatal("unsafe resource lookup succeeded")
	}
	if _, err := toolset[2].ExecuteContext(ctx, `{"name":"tool-test","command":"echo test"}`); err == nil {
		t.Fatal("script ran without sandbox")
	}
	if err := store.SetEnabled("tool-test", false); err != nil {
		t.Fatal(err)
	}
	if _, err := toolset[1].ExecuteContext(ctx, `{"name":"tool-test","path":"references/test.md"}`); err == nil {
		t.Fatal("disabled resource accessible")
	}
	if _, err := toolset[0].ExecuteContext(context.Background(), `{"name":"tool-test"}`); err == nil {
		t.Fatal("missing session accepted")
	}
	manual, err := skills.ParsePackage(map[string][]byte{"SKILL.md": []byte("---\nname: manual\ndescription: Manual\ndisable-model-invocation: true\n---\nManual instructions")}, "")
	if err != nil {
		t.Fatal(err)
	}
	manual.Info.Enabled = true
	if err := store.ImportPackages([]skills.Package{manual}); err != nil {
		t.Fatal(err)
	}
	if _, err := toolset[0].ExecuteContext(ctx, `{"name":"manual"}`); err == nil || !strings.Contains(err.Error(), "手动") {
		t.Fatal("manual-only skill auto-loaded")
	}
}
