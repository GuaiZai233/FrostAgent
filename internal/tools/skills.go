package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
)

// SkillTools preserves direct construction outside runtime assembly.
func SkillTools(store *skills.Store, backend sandbox.Backend, sessions *llm.SessionManager) []Tool {
	return NativeSkillTools(&skills.Module{Store: store}, backend, sessions)
}

func NativeSkillTools(module *skills.Module, backend sandbox.Backend, sessions *llm.SessionManager) []Tool {
	if module == nil || module.Store == nil {
		return nil
	}
	parameters := map[string]any{"type": "object", "properties": map[string]any{
		"name":    map[string]any{"type": "string", "description": "技能名称"},
		"path":    map[string]any{"type": "string", "description": "技能目录内的相对资源路径"},
		"command": map[string]any{"type": "string", "description": "在包含技能所有资源的沙箱目录内执行的 shell 命令"},
		"timeout": map[string]any{"type": "integer", "description": "超时秒数，默认 30，最大 120"},
	}, "required": []string{"name"}}
	makeTool := func(name, description string) Tool {
		return Tool{name: name, description: description, parameter: parameters, executeContext: func(ctx context.Context, args string) (string, error) {
			var request skills.ToolInput
			if err := json.Unmarshal([]byte(args), &request); err != nil {
				return "", err
			}
			return module.Invoke(ctx, name, request, func() (skills.ToolSession, error) {
				return resolveSkillSession(ctx, sessions, backend)
			})
		}}
	}
	return []Tool{
		makeTool(skills.LoadTool, "按需加载已启用的技能。读取技能描述判断是否适用；手动技能只能由用户通过 /技能名 触发。"),
		makeTool(skills.ReadTool, "读取当前已加载技能内的文本资源，支持 references、scripts 等相对路径。"),
		makeTool(skills.RunTool, "在隔离沙箱中准备当前技能全部文件，然后执行 shell 命令；SKILL_DIR 和 CLAUDE_SKILL_DIR 指向技能目录。需要启用沙箱，绝不在宿主机执行。"),
	}
}

func resolveSkillSession(ctx context.Context, sessions *llm.SessionManager, backend sandbox.Backend) (skills.ToolSession, error) {
	run, ok := llm.RunContextFromContext(ctx)
	if !ok || run.SessionID == "" || sessions == nil {
		return skills.ToolSession{}, errors.New("技能工具需要当前会话")
	}
	session, ok := sessions.Get(run.SessionID)
	if !ok {
		return skills.ToolSession{}, errors.New("当前会话不存在")
	}
	sess, ok := session.(*llm.SessionContext)
	if !ok {
		return skills.ToolSession{}, errors.New("当前会话不支持技能")
	}
	if run.Epoch != 0 && sess.Epoch() != run.Epoch {
		return skills.ToolSession{}, errors.New("会话已重置，技能调用已失效")
	}
	if run.SkillState != nil {
		sess = run.SkillState
	}
	return skills.ToolSession{State: sess, Epoch: run.Epoch, Run: func(pkg skills.Package, command string, timeout time.Duration) (string, error) {
		result, cwd, err := skills.Run(ctx, backend, run.SessionID, pkg, command, timeout)
		if err != nil {
			return "", fmt.Errorf("技能沙箱执行失败: %w", err)
		}
		stdout, outTruncated := boundStream(result.Stdout, executeCommandMaxStreamEncodedBytes)
		stderr, errTruncated := boundStream(result.Stderr, executeCommandMaxStreamEncodedBytes)
		encoded, err := json.Marshal(struct {
			CommandToolOutput
			Cwd string `json:"cwd"`
		}{CommandToolOutput{Stdout: stdout, Stderr: stderr, ExitCode: result.ExitCode, TimedOut: result.TimedOut, StdoutTruncated: result.StdoutTruncated, StderrTruncated: result.StderrTruncated, FrostAgentStdoutTruncated: outTruncated, FrostAgentStderrTruncated: errTruncated, DurationMs: result.Duration.Milliseconds()}, cwd})
		return string(encoded), err
	}}, nil
}
