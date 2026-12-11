package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
)

func ScheduleTaskTool(service *scheduledtasks.Service, scope *runtimescope.Scope) Tool {
	allowed := func(ctx context.Context) bool {
		run, ok := llm.RunContextFromContext(ctx)
		return ok && run.IncomingUserMessage && !run.Mock && !run.Proactive && run.TempChat == nil && run.SessionID != "" &&
			run.AdapterID == "onebot" && memory.IsQQPlatform(run.ActorPlatform) && admincmd.IsAdmin(run.ActorUserID, scope)
	}
	return Tool{
		name: "create_scheduled_task",
		description: "创建 FrostAgent 原生定时任务（仅限管理员，发送目标固定为当前会话）。" +
			"一次性和周期二选一；未明确时间或时区时先确认。Agent 查询工具只能在控制面板授权；若任务需要查询，请先以 enabled=false 保存，并提醒管理员到面板授权和启用。" +
			"仅在工具返回创建成功后确认；若任务已启用，明确回复下次执行的日期、时间、时区和目标会话。",
		configuredForContext: allowed,
		parameter: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"name":     map[string]any{"type": "string", "description": "简短任务名"},
				"kind":     map[string]any{"type": "string", "enum": []string{"message", "agent"}},
				"cron":     map[string]any{"type": "string", "description": "周期任务：五段 Cron，分 时 日 月 周"},
				"run_at":   map[string]any{"type": "string", "description": "一次性任务：含时区偏移的 RFC3339 时间"},
				"timezone": map[string]any{"type": "string", "description": "IANA 时区，例如 Asia/Shanghai"},
				"content":  map[string]any{"type": "string", "description": "固定通知文本，或定时 Agent 的独立指令"},
				"enabled":  map[string]any{"type": "boolean", "description": "是否启用，默认 true；需要先授权查询工具时设为 false"},
			},
			"required": []string{"name", "kind", "timezone", "content"},
		},
		executeResult: func(ctx context.Context, args string) (core.ToolExecutionResult, error) {
			if !allowed(ctx) {
				return core.ToolExecutionResult{Content: "只能由 QQ 管理员在真实、普通对话中创建定时任务。", HistoryRestricted: true}, nil
			}
			var input struct {
				Name     string     `json:"name"`
				Kind     string     `json:"kind"`
				Cron     string     `json:"cron"`
				RunAt    *time.Time `json:"run_at"`
				Timezone string     `json:"timezone"`
				Content  string     `json:"content"`
				Enabled  *bool      `json:"enabled"`
			}
			if err := json.Unmarshal([]byte(args), &input); err != nil {
				return core.ToolExecutionResult{Content: "定时任务参数格式无效；一次性时间需要 RFC3339 格式。", HistoryRestricted: true}, nil
			}
			run, _ := llm.RunContextFromContext(ctx)
			target, kind := run.ActorUserID, "private"
			if run.RouteScope.GroupID != "" {
				target, kind = run.RouteScope.GroupID, "group"
			}
			task, err := service.Create(ctx, scheduledtasks.Task{
				Name: input.Name, Kind: input.Kind, Cron: input.Cron, RunAt: input.RunAt,
				Timezone: input.Timezone, Content: input.Content, Enabled: input.Enabled == nil || *input.Enabled,
				Platform: "qq", AdapterID: "onebot", TargetID: target, MessageType: kind,
			})
			if err != nil {
				if errors.Is(err, scheduledtasks.ErrInvalid) {
					err = invalidToolArguments("请检查任务名称、类型、内容和时区，并提供 cron 或未来的 run_at", err)
				}
				return core.ToolExecutionResult{Content: reportToolFailure(ctx, "无法创建定时任务", err), HistoryRestricted: true}, nil
			}
			if task.NextRunAt == nil {
				return textResult(fmt.Sprintf("已保存未启用的定时任务（%s），目标会话：%s %s。请在定时任务面板复核配置后启用。", task.ID, kind, target)), nil
			}
			location, err := time.LoadLocation(task.Timezone)
			if err != nil {
				location = time.UTC
			}
			next := task.NextRunAt.In(location).Format(time.RFC3339)
			return textResult(fmt.Sprintf("已创建定时任务（%s）。下次执行：%s（配置时区：%s）；目标会话：%s %s。",
				task.ID, next, task.Timezone, kind, target)), nil
		},
	}
}
