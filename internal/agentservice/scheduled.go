package agentservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

const (
	scheduledToolLimit     = 4
	scheduledToolDataLimit = 8192
)

// ScheduledInput is supplied by the trusted scheduler, never by a guest. It
// retains ownership of the task identity, preview flag and live connector grants.
type ScheduledInput struct {
	TaskID      string
	Instruction string
	LocalTime   string
	Timezone    string
	Scope       modelservice.Scope
	Preview     bool
	Tools       []ScheduledTool
}

type ScheduledTool struct {
	Definition core.Tool
	Call       func(context.Context, string) (string, error)
}

type ScheduledResult struct {
	Output string
	Silent bool
	Usage  int
	Model  string
}

type ScheduledRunner func(context.Context, ScheduledInput) (ScheduledResult, error)

// PrepareScheduled pins the provider's route before review, preserving model
// selection and failure accounting. It receives no instruction or authority.
type PrepareScheduled func(context.Context, modelservice.Scope) (string, ScheduledHandler, error)
type ScheduledHandler func(context.Context, ScheduledTask) (ScheduledResult, error)

// ScheduledTask is the reviewed provider input. Query is scoped to this call;
// it returns results in batch order and the current temporary warning.
type ScheduledTask struct {
	Instruction string
	LocalTime   string
	Timezone    string
	Tools       []core.Tool
	Warning     string
	Query       func([]core.ToolCall) ([]string, string, error) `json:"-"`
}

// RunLegacyScheduled is only for an engine assembled outside pluginlife. The
// service binding always constructs its own gate and checks both generations.
func RunLegacyScheduled(ctx context.Context, in ScheduledInput, gate *Gate, model string, handle ScheduledHandler) (ScheduledResult, error) {
	return runScheduled(ctx, in, gate, model, handle, ctx.Err)
}

func runScheduled(ctx context.Context, in ScheduledInput, gate *Gate, model string, handle ScheduledHandler, live func() error) (ScheduledResult, error) {
	result := ScheduledResult{Model: model}
	if handle == nil {
		return result, pluginlife.ErrOperation
	}
	q := &scheduledQueries{gate: gate, live: live, tools: make(map[string]ScheduledTool, len(in.Tools))}
	if err := q.check(ctx, security.StageIngress, security.SourceUserDirect, in.Instruction, ""); err != nil {
		return result, err
	}
	task := ScheduledTask{Instruction: in.Instruction, LocalTime: in.LocalTime, Timezone: in.Timezone, Warning: q.warning}
	for _, tool := range in.Tools {
		name := tool.Definition.Name
		if _, exists := q.tools[name]; name == "" || name == agent.StaySilentToolName || tool.Call == nil || exists {
			return result, errors.New("定时任务工具配置无效或有重名")
		}
		// MCP catalog schemas may contain nested mutable maps and slices. Copy
		// just the schema, preserving large numeric values as in toolruntime.
		definition := tool.Definition
		schema, err := json.Marshal(definition.Parameters)
		if err != nil {
			return result, errors.New("定时任务工具配置无效或有重名")
		}
		definition.Parameters = nil
		decoder := json.NewDecoder(bytes.NewReader(schema))
		decoder.UseNumber()
		if err := decoder.Decode(&definition.Parameters); err != nil {
			return result, errors.New("定时任务工具配置无效或有重名")
		}
		q.tools[name] = tool
		task.Tools = append(task.Tools, definition)
	}
	if err := live(); err != nil {
		return result, err
	}
	out, err := q.invoke(ctx, task, handle)
	result.Usage = out.Usage
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := live(); err != nil {
		return result, err
	}
	if out.Silent {
		result.Silent = true
		return result, nil
	}
	text := strings.TrimSpace(out.Output)
	if text == "" || len(text) > scheduledToolDataLimit || text == agent.AssistantSilentMarker {
		return result, errors.New("模型没有生成有效的定时任务结果")
	}
	if err := q.check(ctx, security.StageModelOutput, security.SourceModelOutput, text, ""); err != nil {
		return result, err
	}
	result.Output = text
	return result, nil
}

type scheduledQueries struct {
	gate    *Gate
	live    func() error
	tools   map[string]ScheduledTool
	warning string
	count   int
	failed  error
}

func (q *scheduledQueries) invoke(ctx context.Context, task ScheduledTask, handle ScheduledHandler) (out ScheduledResult, err error) {
	call, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	defer func() {
		// Cancel first, then drain even on panic. A retained callback must not
		// keep the task's connector grants or controller alive.
		cancel()
		mu.Lock()
		defer mu.Unlock()
		if q.failed != nil {
			err = q.failed
		}
		q, call = nil, nil
	}()
	task.Query = func(calls []core.ToolCall) ([]string, string, error) {
		mu.Lock()
		defer mu.Unlock()
		if q == nil || call.Err() != nil {
			return nil, "", pluginlife.ErrRetired
		}
		if q.failed != nil {
			return nil, "", q.failed
		}
		q.failed = pluginlife.ErrOperation // fail closed even if the handler recovers a connector panic
		values, warning, err := q.batch(call, calls)
		q.failed = err
		return values, warning, err
	}
	return handle(call, task)
}

func (q *scheduledQueries) check(ctx context.Context, stage security.WatchdogStage, source security.WatchdogSource, value, tool string) error {
	if err := q.live(); err != nil {
		return err
	}
	if q.gate == nil {
		return ctx.Err()
	}
	d := q.gate.Evaluate(ctx, stage, source, value, tool)
	if security.Blocks(d.Action) || d.Action == security.WatchdogFilter {
		return fmt.Errorf("定时任务未通过内容安全检查（%s）", stage)
	}
	if d.WarningNotice != "" {
		q.warning = d.WarningNotice
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return q.live()
}

// Validate the entire batch before invoking any connector. A failed query
// cannot be ignored by a provider and turned into a successful silent result.
func (q *scheduledQueries) batch(ctx context.Context, calls []core.ToolCall) (values []string, warning string, err error) {
	if len(calls) == 0 || len(calls) > scheduledToolLimit-q.count {
		return nil, "", errors.New("定时任务工具调用已达到上限")
	}
	calls = slices.Clone(calls)
	ids := make(map[string]bool, len(calls))
	for _, call := range calls {
		name, args := call.Function.Name, strings.TrimSpace(call.Function.Arguments)
		if name == agent.StaySilentToolName {
			return nil, "", errors.New("定时任务的静默调用不可与其他操作组合")
		}
		if _, allowed := q.tools[name]; !allowed {
			return nil, "", errors.New("模型请求了未授权的定时任务工具")
		}
		if call.ID == "" || ids[call.ID] || len(args) > scheduledToolDataLimit ||
			(args != "" && (!strings.HasPrefix(args, "{") || !json.Valid([]byte(args)))) {
			return nil, "", errors.New("模型返回了无效的定时任务工具调用")
		}
		ids[call.ID] = true
		if err := q.check(ctx, security.StageToolArgument, security.SourceToolArgument, args, name); err != nil {
			return nil, "", err
		}
	}
	for _, call := range calls {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if err := q.live(); err != nil {
			return nil, "", err
		}
		name := call.Function.Name
		value, err := q.tools[name].Call(ctx, strings.TrimSpace(call.Function.Arguments))
		if err != nil {
			return nil, "", fmt.Errorf("定时任务查询工具调用失败（%s）：%w", name, err)
		}
		if len(value) > scheduledToolDataLimit {
			return nil, "", errors.New("定时任务工具输出超限")
		}
		if err := q.check(ctx, security.StageToolResult, security.SourceToolResult, value, name); err != nil {
			return nil, "", err
		}
		values = append(values, value)
		q.count++
	}
	return values, q.warning, nil
}
