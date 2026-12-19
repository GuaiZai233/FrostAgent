package tools_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	const path = "/sandbox/a b/it's.txt \t"
	backend := &fakeSandboxBackend{execFunc: func(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		return readResult(`{"data":"` + base64.StdEncoding.EncodeToString([]byte("hello!")) + `"}`), nil
	}}
	out, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/a b/it's.txt \t","max_bytes":5}`)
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
	if got.Content != "hello" || !got.Truncated || got.Path != path {
		t.Fatalf("read = %+v", got)
	}
	calls := backend.getCalls()
	if len(calls) != 1 || calls[0].SessionID != "session-files" {
		t.Fatalf("calls = %+v", calls)
	}
	if !strings.Contains(calls[0].Command, "O_NOFOLLOW") || !strings.Contains(calls[0].Command, readRequestArg(strings.TrimPrefix(path, "/sandbox/"), 8)) {
		t.Fatalf("read does not use the exact no-symlink path or the limit is wrong: %s", calls[0].Command)
	}
}

func TestSandboxWriteFilePreservesTrailingPathWhitespace(t *testing.T) {
	const path = "/sandbox/dir/report.txt \t"
	const content = "exact path"
	backend := &fakeSandboxBackend{execFunc: func(_ context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		start := strings.LastIndex(req.Command, " '")
		if start < 0 || !strings.HasSuffix(req.Command, "'") {
			t.Fatal("missing encoded write request")
		}
		encoded, err := base64.StdEncoding.DecodeString(req.Command[start+2 : len(req.Command)-1])
		if err != nil {
			t.Fatal(err)
		}
		var q struct {
			Root, Path, Op, Data string
		}
		if err := json.Unmarshal(encoded, &q); err != nil {
			t.Fatal(err)
		}
		if req.SessionID != "session-files" || q.Root+"/"+q.Path != path {
			t.Fatalf("%s targets %q in session %q, want %q", q.Op, q.Root+"/"+q.Path, req.SessionID, path)
		}
		if q.Op == "begin" && q.Data != base64.StdEncoding.EncodeToString([]byte(content)) {
			t.Fatalf("unexpected write payload %q", q.Data)
		}
		return readResult(`{"ok":true}`), nil
	}}
	out, err := tools.SandboxWriteFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/dir/report.txt \t","content":"exact path"}`)
	if err != nil || !strings.Contains(out, path) || len(backend.getCalls()) != 2 {
		t.Fatalf("write = %q, err = %v, calls = %d", out, err, len(backend.getCalls()))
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
		"too many bytes":     readResult(`{"data":"YWJjZGU="}`), // 5 bytes, limit 1 plus 3 lookahead
		"truncated":          {Stdout: `{"data":""}`, ExitCode: new(int), StdoutTruncated: true},
	} {
		backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) { return result, nil }}
		if _, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), `{"path":"/sandbox/link","max_bytes":1}`); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestSandboxReadFileValidatesUTF8AtCutoff(t *testing.T) {
	for _, tc := range []struct {
		name, data, want string
		limit            int
		truncated        bool
		invalid          bool
	}{
		{name: "four byte rune split after one byte", data: "ab😀", want: "ab", limit: 3, truncated: true},
		{name: "four byte rune split after three bytes", data: "😀", want: "", limit: 3, truncated: true},
		{name: "complete prefix", data: "aé", want: "aé", limit: 3},
		{name: "literal replacement character", data: "�", want: "�", limit: 3},
		{name: "invalid byte after cutoff only", data: "abc\xff", want: "abc", limit: 3, truncated: true},
		{name: "invalid lead byte before cutoff", data: "ab\xffz", limit: 3, invalid: true},
		{name: "stray continuation before cutoff", data: "ab\x80z", limit: 3, invalid: true},
		{name: "invalid continuation past cutoff", data: "ab\xf0\x9f!z", limit: 3, invalid: true},
		{name: "overlong encoding across cutoff", data: "ab\xe0\x80\x80", limit: 3, invalid: true},
		{name: "incomplete rune at end of file", data: "ab\xf0\x9f", limit: 3, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeSandboxBackend{execFunc: func(context.Context, sandbox.ExecRequest) (sandbox.ExecResult, error) {
				return readResult(`{"data":"` + base64.StdEncoding.EncodeToString([]byte(tc.data)) + `"}`), nil
			}}
			args := fmt.Sprintf(`{"path":"/sandbox/text.txt","max_bytes":%d}`, tc.limit)
			out, err := tools.SandboxReadFileTool(backend).ExecuteContext(sandboxFileCtx(), args)
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "UTF-8") || out != "" {
					t.Fatalf("expected a UTF-8 error, got output %q, err = %v", out, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Content   string `json:"content"`
				Truncated bool   `json:"truncated"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil || got.Content != tc.want || got.Truncated != tc.truncated {
				t.Fatalf("read = %+v, err = %v; want content %q truncated %t", got, err, tc.want, tc.truncated)
			}
		})
	}
}

func TestSandboxReadFileStaysWithinOutputCap(t *testing.T) {
	// The escaped JSON exceeds 128 KiB, and multiplying the raw length by
	// the output budget would overflow a signed 32-bit int to a negative value.
	content := "<&>" + strings.Repeat("\x01", 24<<10)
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
