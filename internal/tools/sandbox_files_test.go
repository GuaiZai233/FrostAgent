package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

func sandboxFileCtx() context.Context {
	return llm.WithRunContext(context.Background(), llm.RunContext{SessionID: "session-files"})
}

func TestSandboxReadFileReadsBoundedPrefix(t *testing.T) {
	backend := &fakeSandboxBackend{execFunc: func(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		zero := 0
		return sandbox.ExecResult{Stdout: "hello world", ExitCode: &zero}, nil
	}}
	out, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/a b/it's.txt","max_bytes":5}`)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Path      string `json:"path"`
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Content != "hello" || !got.Truncated || got.Path != "/sandbox/a b/it's.txt" {
		t.Fatalf("read = %+v", got)
	}
	calls := backend.getCalls()
	if len(calls) != 1 || calls[0].SessionID != "session-files" {
		t.Fatalf("calls = %+v", calls)
	}
	if !strings.Contains(calls[0].Command, `'/sandbox/a b/it'\''s.txt'`) || !strings.Contains(calls[0].Command, "head -c 6") {
		t.Fatalf("path not shell-quoted or limit wrong: %s", calls[0].Command)
	}
}

func TestSandboxFileToolsValidateInput(t *testing.T) {
	backend := &fakeSandboxBackend{}
	read := tools.SandboxReadFileTool(backend)
	write := tools.SandboxWriteFileTool(backend)
	cases := []struct {
		name string
		tool tools.Tool
		ctx  context.Context
		args string
	}{
		{"read outside sandbox", read, sandboxFileCtx(), `{"path":"/etc/passwd"}`},
		{"read parent escape", read, sandboxFileCtx(), `{"path":"/sandbox/../etc/passwd"}`},
		{"read without session", read, context.Background(), `{"path":"/sandbox/a.txt"}`},
		{"write outside sandbox", write, sandboxFileCtx(), `{"path":"/tmp/a.txt","content":"x"}`},
		{"write empty", write, sandboxFileCtx(), `{"path":"/sandbox/a.txt","content":""}`},
		{"write without session", write, context.Background(), `{"path":"/sandbox/a.txt","content":"x"}`},
	}
	for _, tc := range cases {
		if _, err := tc.tool.ExecuteContext(tc.ctx, tc.args); err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
	}
	if calls := backend.getCalls(); len(calls) != 0 {
		t.Fatalf("invalid input reached the sandbox: %+v", calls)
	}
}

func TestSandboxReadFileReportsMissingFile(t *testing.T) {
	backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
		two := 2
		return sandbox.ExecResult{Stderr: "not a regular file", ExitCode: &two}, nil
	}}
	if _, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/missing.txt"}`); err == nil {
		t.Fatal("missing file should be an error")
	}
}

func TestSandboxFileToolsHandleDisabledSandbox(t *testing.T) {
	backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
		return sandbox.ExecResult{}, sandbox.ErrSandboxDisabled
	}}
	for _, tc := range []struct {
		tool tools.Tool
		args string
	}{
		{tools.SandboxReadFileTool(backend), `{"path":"/sandbox/a.txt"}`},
		{tools.SandboxWriteFileTool(backend), `{"path":"/sandbox/a.txt","content":"x"}`},
	} {
		out, err := tc.tool.ExecuteContext(sandboxFileCtx(), tc.args)
		if err != nil || !strings.Contains(out, "沙箱功能已被禁用") {
			t.Fatalf("%s: out = %q err = %v", tc.tool.Name(), out, err)
		}
	}
}
