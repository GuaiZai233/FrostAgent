package tools

import (
	"bytes"
	"context"
	"encoding/base64"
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

// sandboxFileError turns a sandbox failure into a tool error. A disabled
// sandbox is an error too, so callers never count the call as a success.
func sandboxFileError(err error) (string, error) {
	if errors.Is(err, sandbox.ErrSandboxDisabled) {
		return "", errors.New("沙箱功能已被禁用，无法读写文件")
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
			name, recognized, err := sandbox.FilePath(params.Path)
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
			// sandbox.ReadFile rejects oversized files. Read a bounded prefix
			// with enough lookahead to validate any rune crossing the cutoff.
			readLimit := limit + utf8.UTFMax - 1
			result, err := backend.Exec(ctx, sandbox.ExecRequest{
				SessionID: sessionID,
				Cwd:       "/sandbox",
				Timeout:   30 * time.Second,
				Command:   sandboxPrefixReadCommand(strings.TrimPrefix(name, "/sandbox/"), readLimit),
			})
			if err != nil {
				return sandboxFileError(err)
			}
			if result.TimedOut || result.ExitCode == nil || *result.ExitCode != 0 || result.StdoutTruncated {
				return "", fmt.Errorf("读取 %s 失败或输出被截断", name)
			}
			var chunk struct {
				Data  string `json:"data"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal([]byte(result.Stdout), &chunk); err != nil {
				return "", fmt.Errorf("读取 %s 时沙箱返回了无效数据", name)
			}
			if chunk.Error != "" {
				return "", fmt.Errorf("%s 不存在、不可读或不是普通文件；不支持符号链接", name)
			}
			data, err := base64.StdEncoding.Strict().DecodeString(chunk.Data)
			if err != nil || int64(len(data)) > readLimit {
				return "", fmt.Errorf("读取 %s 时沙箱返回了无效数据", name)
			}
			end := min(int(limit), len(data))
			truncated := end < len(data)
			for offset := 0; offset < end; {
				r, size := utf8.DecodeRune(data[offset:])
				if r == utf8.RuneError && size == 1 {
					return "", fmt.Errorf("%s 不是 UTF-8 文本文件，请用 execute_command 查看（例如 xxd 或 file）", name)
				}
				if offset+size > end {
					// Only omit a complete, valid rune split by the cutoff.
					end = offset
					break
				}
				offset += size
			}
			return encodeSandboxRead(name, data[:end], truncated)
		},
	}
}

// sandboxReadOutputBudget keeps the encoded result below the main loop's
// tool output cap, whose generic truncation would break the JSON.
const sandboxReadOutputBudget = llm.MaxToolOutputBytes - 1<<10

// encodeSandboxRead encodes a read result within sandboxReadOutputBudget.
// JSON escaping can grow control characters up to six times, so the content
// is shortened until the encoded form fits.
func encodeSandboxRead(name string, data []byte, truncated bool) (string, error) {
	for {
		out, err := marshalNoHTMLEscape(map[string]any{"path": name, "content": string(data), "truncated": truncated})
		if err != nil {
			return "", err
		}
		if len(out) <= sandboxReadOutputBudget {
			return out, nil
		}
		cut := int(int64(len(data)) * sandboxReadOutputBudget / int64(len(out)))
		if cut >= len(data) {
			cut = len(data) - 1
		}
		for cut > 0 && !utf8.RuneStart(data[cut]) {
			cut--
		}
		data, truncated = data[:cut], true
	}
}

// marshalNoHTMLEscape encodes v without escaping <, > and &, which would
// otherwise grow code and shell text by up to six times.
func marshalNoHTMLEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// sandboxPrefixReadPython reads at most limit bytes of a regular file below
// /sandbox. Like sandbox.ReadFile, it opens every path component relative to
// its parent with O_NOFOLLOW, so symlinks cannot redirect the read outside
// the sandbox. The bytes are returned base64-encoded inside JSON so binary
// data and trailing newlines survive the exec transport unchanged.
const sandboxPrefixReadPython = `import os,sys,json,base64,stat
q=json.loads(base64.b64decode(sys.argv[1]))
fds=[]
try:
    fd=os.open("/sandbox",os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    fds.append(fd)
    parts=q["path"].split("/")
    if not parts or any(p in ("", ".", "..") for p in parts):
        raise ValueError("invalid_path")
    for part in parts[:-1]:
        fd=os.open(part,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW,dir_fd=fd)
        fds.append(fd)
    fd=os.open(parts[-1],os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK,dir_fd=fd)
    fds.append(fd)
    if not stat.S_ISREG(os.fstat(fd).st_mode):
        raise ValueError("not_regular")
    data=b""
    while len(data)<q["limit"]:
        part=os.read(fd,q["limit"]-len(data))
        if not part:
            break
        data+=part
    print(json.dumps({"data":base64.b64encode(data).decode("ascii")}))
except ValueError as e:
    print(json.dumps({"error":str(e)}))
except OSError:
    print(json.dumps({"error":"unreadable"}))
finally:
    for fd in reversed(fds):
        os.close(fd)
`

func sandboxPrefixReadCommand(relPath string, limit int64) string {
	req, _ := json.Marshal(map[string]any{"path": relPath, "limit": limit})
	return "python3 -I -c " + shellQuote(sandboxPrefixReadPython) + " " + shellQuote(base64.StdEncoding.EncodeToString(req))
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
			name, recognized, err := sandbox.FilePath(params.Path)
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
			if err := sandbox.WriteFileKeepMode(ctx, backend, sessionID, name, []byte(params.Content)); err != nil {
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
