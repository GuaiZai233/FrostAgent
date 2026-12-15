package skills

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	LoadTool = "load_skill"
	ReadTool = "read_skill_resource"
	RunTool  = "run_skill"
)

// Keep the anonymous wire type: JSON decode errors are model-visible.
type ToolInput = struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// ToolSession is scoped to one checked request. The host binds Run to the
// trusted session, cancellation context and instance sandbox, never model input.
type ToolSession struct {
	State Session
	Epoch uint64
	Run   func(Package, string, time.Duration) (string, error)
}

// Invoke resolves the session only after checking the enabled package and
// cancellation, preserving the order of errors visible to the model.
func (m *Module) Invoke(ctx context.Context, tool string, input ToolInput, resolve func() (ToolSession, error)) (string, error) {
	pkg, err := m.Store.Enabled(input.Name)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sess, err := resolve()
	if err != nil {
		return "", err
	}
	if tool == LoadTool {
		if pkg.Info.ManualOnly {
			return "", errors.New("该技能仅允许用户通过 /" + pkg.Info.Name + " 手动调用")
		}
		if err := sess.State.ApplySkill(pkg.Info.Name, Activation{Revision: pkg.Info.Revision}, sess.Epoch, nil); err != nil {
			return "", err
		}
		return "技能已加载；正文将加入当前会话的系统上下文。\n" + strings.Join(pkg.Info.Warnings, "\n") + "\n资源文件: " + strings.Join(pkg.Info.Files[:min(len(pkg.Info.Files), 40)], ", "), nil
	}
	if !sess.State.HasActiveSkill(pkg.Info.Name, pkg.Info.Revision) {
		return "", errors.New("请先 load_skill 或由用户手动调用该技能")
	}
	switch tool {
	case ReadTool:
		if !ValidPath(input.Path) {
			return "", errors.New("资源路径无效")
		}
		data, exists := pkg.Files[input.Path]
		if !exists {
			return "", errors.New("资源不存在")
		}
		if len(data) > MaxResourceBytes || !utf8.Valid(data) {
			return "", errors.New("资源为二进制或超过 48 KiB，请通过 run_skill 在沙箱中使用")
		}
		return string(data), nil
	case RunTool:
		if input.Timeout == 0 {
			input.Timeout = 30
		}
		return sess.Run(pkg, input.Command, time.Duration(input.Timeout)*time.Second)
	default:
		return "", errors.New("未知技能工具")
	}
}
