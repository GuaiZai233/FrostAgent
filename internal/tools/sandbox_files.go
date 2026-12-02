package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

const (
	// sandboxReadDefaultBytes is the default read size; it keeps a single read
	// well inside the main loop's tool output cap.
	sandboxReadDefaultBytes = 32 << 10
	// sandboxReadMaxBytes caps one read. Larger files are read with offsets
	// through execute_command (for example head/tail/sed).
	sandboxReadMaxBytes = 48 << 10
	// sandboxWriteMaxBytes caps one write; the tool argument already passed
	// through the model, so anything larger is a mistake.
	sandboxWriteMaxBytes = 1 << 20
)

func sandboxSessionID(ctx context.Context) (string, error) {
	runCtx, ok := llm.RunContextFromContext(ctx)
	if !ok || strings.TrimSpace(runCtx.SessionID) == "" {
		return "", errors.New("沙箱文件操作需要当前会话；不会回退到宿主机文件")
	}
	return runCtx.SessionID, nil
}

func sandboxFileError(err error) (string, error) {
	if errors.Is(err, sandbox.ErrSandboxDisabled) {
		return "沙箱功能已被禁用，无法读写文件。", nil
	}
	return "", err
}

// SandboxReadFileTool reads a text file from the session sandbox. It is meant
// for subagents and is not offered to the main model.
func SandboxReadFileTool(backend sandbox.Backend) Tool {
	return Tool{
		name:        subagent.ToolReadFile,
		description: "读取沙箱内的文本文件（路径必须位于 /sandbox/ 下）。默认最多读取 32 KiB，最大 48 KiB；更大的文件请用 execute_command 配合 head/tail/sed 分段查看。",
		parameter: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件绝对路径，例如 /sandbox/subagents/sa_xxx/main.go",
				},
				"max_bytes": map[string]any{
					"type":        "integer",
					"description": "最多读取的字节数，默认 32768，最大 49152",
				},
			},
			"required": []string{"path"},
		},
		executeContext: func(ctx context.Context, args string) (string, error) {
			var params struct {
				Path     string `json:"path"`
				MaxBytes int64  `json:"max_bytes"`
			}
			if err := json.Unmarshal([]byte(args), &params); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			name, recognized, err := sandbox.FilePath(strings.TrimSpace(params.Path))
			if err != nil {
				return "", err
			}
			if !recognized {
				return "", errors.New("path 必须位于 /sandbox/ 下")
			}
			limit := params.MaxBytes
			if limit <= 0 {
				limit = sandboxReadDefaultBytes
			}
			if limit > sandboxReadMaxBytes {
				limit = sandboxReadMaxBytes
			}
			sessionID, err := sandboxSessionID(ctx)
			if err != nil {
				return "", err
			}
			if backend == nil {
				return sandboxFileError(sandbox.ErrSandboxDisabled)
			}
			// sandbox.ReadFile rejects files above its limit, so read a bounded
			// prefix directly. Read one byte more than allowed to detect
			// truncation.
			result, err := backend.Exec(ctx, sandbox.ExecRequest{
				SessionID: sessionID,
				Cwd:       "/sandbox",
				Timeout:   30 * time.Second,
				Command:   fmt.Sprintf(`f=%s; if [ ! -f "$f" ]; then echo "not a regular file" >&2; exit 2; fi; head -c %d -- "$f"`, shellQuote(name), limit+1),
			})
			if err != nil {
				return sandboxFileError(err)
			}
			if result.TimedOut || result.ExitCode == nil || *result.ExitCode != 0 {
				return "", fmt.Errorf("%s 不存在、不可读或不是普通文件", name)
			}
			data := []byte(result.Stdout)
			truncated := int64(len(data)) > limit || result.StdoutTruncated
			if int64(len(data)) > limit {
				data = data[:limit]
			}
			if truncated {
				// Drop a rune split by the cut (at most 3 trailing bytes).
				for drop := 0; drop < utf8.UTFMax-1 && len(data) > 0 && !utf8.Valid(data); drop++ {
					data = data[:len(data)-1]
				}
			}
			if !utf8.Valid(data) {
				return "", fmt.Errorf("%s 不是 UTF-8 文本文件，请用 execute_command 查看（例如 xxd 或 file）", name)
			}
			out, err := json.Marshal(map[string]any{"path": name, "content": string(data), "truncated": truncated})
			if err != nil {
				return "", err
			}
			return string(out), nil
		},
	}
}

// SandboxWriteFileTool writes a text file into the session sandbox, creating
// parent directories. It is meant for subagents and is not offered to the
// main model.
func SandboxWriteFileTool(backend sandbox.Backend) Tool {
	return Tool{
		name:        subagent.ToolWriteFile,
		description: "把文本内容写入沙箱文件（路径必须位于 /sandbox/ 下，会自动创建父目录，已存在则覆盖）。单次最多 1 MiB。",
		parameter: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "文件绝对路径，例如 /sandbox/subagents/sa_xxx/main.go",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "完整文件内容",
				},
			},
			"required": []string{"path", "content"},
		},
		executeContext: func(ctx context.Context, args string) (string, error) {
			var params struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal([]byte(args), &params); err != nil {
				return "", fmt.Errorf("参数解析失败: %w", err)
			}
			name, recognized, err := sandbox.FilePath(strings.TrimSpace(params.Path))
			if err != nil {
				return "", err
			}
			if !recognized {
				return "", errors.New("path 必须位于 /sandbox/ 下")
			}
			if params.Content == "" {
				return "", errors.New("content 不能为空；需要空文件时请用 execute_command 执行 touch")
			}
			if len(params.Content) > sandboxWriteMaxBytes {
				return "", fmt.Errorf("content 超过单次写入上限 (%d 字节)", sandboxWriteMaxBytes)
			}
			sessionID, err := sandboxSessionID(ctx)
			if err != nil {
				return "", err
			}
			if err := sandbox.WriteFile(ctx, backend, sessionID, name, []byte(params.Content)); err != nil {
				return sandboxFileError(err)
			}
			return fmt.Sprintf("已写入 %s（%d 字节）", name, len(params.Content)), nil
		},
	}
}

// shellQuote quotes s as a single POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
