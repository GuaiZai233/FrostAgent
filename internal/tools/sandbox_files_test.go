package tools_test

import (
	"context"
	"encoding/base64"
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
		return readResult(`{"data":"` + base64.StdEncoding.EncodeToString([]byte("hello!")) + `"}`), nil // limit+1 bytes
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
	if !strings.Contains(calls[0].Command, "O_NOFOLLOW") || !strings.Contains(calls[0].Command, readRequestArg("a b/it's.txt", 6)) {
		t.Fatalf("read does not use the no-symlink reader or the limit is wrong: %s", calls[0].Command)
	}
}

func readResult(stdout string) sandbox.ExecResult {
	zero := 0
	return sandbox.ExecResult{Stdout: stdout, ExitCode: &zero}
}

// readRequestArg is the encoded request the reader receives for path and limit.
func readRequestArg(path string, limit int64) string {
	req, _ := json.Marshal(map[string]any{"path": path, "limit": limit})
	return base64.StdEncoding.EncodeToString(req)
}

func TestSandboxReadFileRejectsUnsafeOrBrokenOutput(t *testing.T) {
	for name, result := range map[string]sandbox.ExecResult{
		"symlink or missing": readResult(`{"error":"unreadable"}`),
		"not json":           readResult("plain text"),
		"bad base64":         readResult(`{"data":"!!!"}`),
		"truncated":          {Stdout: `{"data":""}`, ExitCode: new(int), StdoutTruncated: true},
	} {
		backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) { return result, nil }}
		if _, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/link"}`); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestSandboxReadFileStaysWithinOutputCap(t *testing.T) {
	// Control characters and HTML characters expand when JSON-encoded.
	content := strings.Repeat("\x01<&>", 48<<10/4)
	backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
		return readResult(`{"data":"` + base64.StdEncoding.EncodeToString([]byte(content)) + `"}`), nil
	}}
	out, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/a.txt","max_bytes":49152}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > llm.MaxToolOutputBytes || !json.Valid([]byte(out)) {
		t.Fatalf("output is %d bytes (cap %d), valid JSON %t", len(out), llm.MaxToolOutputBytes, json.Valid([]byte(out)))
	}
	var got struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || !got.Truncated || !strings.HasPrefix(content, got.Content) || !strings.Contains(out, "<&>") {
		t.Fatalf("shrunk read lost its prefix, truncation flag or raw HTML characters: truncated=%t err=%v", got.Truncated, err)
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
		return readResult(`{"error":"unreadable"}`), nil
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
		if err == nil || !strings.Contains(err.Error(), "沙箱功能已被禁用") {
			t.Fatalf("%s: a disabled sandbox must be an error: out = %q err = %v", tc.tool.Name(), out, err)
		}
	}
}
