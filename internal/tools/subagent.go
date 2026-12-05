package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

const subagentMaxTasks = 4

type subagentDispatcher interface {
	SubagentRouteError(llm.RunContext) error
	DispatchSubagents(context.Context, []llm.SubagentDispatchTask) ([]llm.SubagentTicket, error)
}

type subagentTaskArgs struct {
	Agent       string   `json:"agent"`
	Task        string   `json:"task"`
	Context     string   `json:"context"`
	Files       []string `json:"files"`
	ResumeRunID string   `json:"resume_run_id"`
}

func subagentDescription() string {
	var b strings.Builder
	b.WriteString("把任务委派给后台子Agent。工具受理后立即为每项任务返回 task_id，你可以继续处理消息或委派其他任务。每项任务完成时都会独立唤醒你，汇报附带对应的 task_id，无需轮询。子Agent不会直接给用户发消息。\n")
	fmt.Fprintf(&b, "- 一次最多委派 %d 个互不依赖的任务，先完成的任务可以先回报。\n", subagentMaxTasks)
	b.WriteString("- 子Agent看不到对话历史：task 和 context 要写清楚目标、约束、相关沙箱文件和验证要求。Coder 可以在沙箱内写文件、运行和调试代码。\n")
	b.WriteString("- 需要继续可恢复的运行时，使用完成汇报中的 run_id 填写 resume_run_id。task_id 仅供关联受理凭据和完成汇报。\n")
	fmt.Fprintf(&b, "- 如果没有保存 run_id，可以用 %q 继续本会话中该子Agent最近保存的运行。\n", llm.SubagentResumeLatest)
	b.WriteString("可用子Agent：")
	for _, def := range subagent.All() {
		fmt.Fprintf(&b, "\n- %s：%s", def.Name, def.Description)
	}
	return b.String()
}

func subagentParameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tasks": map[string]any{
				"type":        "array",
				"description": "要在后台执行的任务，每项任务单独回报",
				"minItems":    1,
				"maxItems":    subagentMaxTasks,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"agent": map[string]any{
							"type":        "string",
							"enum":        subagent.Names(),
							"description": "子Agent名称",
						},
						"task": map[string]any{
							"type":        "string",
							"description": "要完成的任务，写清楚目标和验收标准；继续之前的运行时写追加的修改要求",
						},
						"context": map[string]any{
							"type":        "string",
							"description": "可选：子Agent需要知道的背景，例如用户原始需求、约束、已有代码说明",
						},
						"files": map[string]any{
							"type":        "array",
							"items":       map[string]any{"type": "string"},
							"description": "可选：相关的沙箱文件路径（/sandbox/...）",
						},
						"resume_run_id": map[string]any{
							"type":        "string",
							"description": "可选：填写可恢复的完成汇报中的 run_id，或填 latest 继续最近保存的运行",
						},
					},
					"required": []string{"agent", "task"},
				},
			},
		},
		"required": []string{"tasks"},
	}
}

// parseSubagentArgs accepts both the batch and legacy single-task forms.
func parseSubagentArgs(args string) ([]llm.SubagentDispatchTask, error) {
	var params struct {
		Tasks        []subagentTaskArgs `json:"tasks"`
		SubagentName string             `json:"subagent_name"`
		Content      string             `json:"content"`
	}
	if err := json.Unmarshal([]byte(args), &params); err != nil {
		return nil, fmt.Errorf("参数解析失败: %w", err)
	}
	tasks := params.Tasks
	if len(tasks) == 0 && (params.SubagentName != "" || params.Content != "") {
		tasks = []subagentTaskArgs{{Agent: params.SubagentName, Task: params.Content}}
	}
	if len(tasks) == 0 {
		return nil, errors.New("tasks 不能为空")
	}
	if len(tasks) > subagentMaxTasks {
		return nil, fmt.Errorf("一次最多委派 %d 个任务，收到 %d 个", subagentMaxTasks, len(tasks))
	}
	batch := make([]llm.SubagentDispatchTask, len(tasks))
	for i, task := range tasks {
		def, ok := subagent.Lookup(task.Agent)
		if !ok {
			return nil, fmt.Errorf("第 %d 个任务的子Agent %q 不存在，可用：%s", i+1, task.Agent, strings.Join(subagent.Names(), ", "))
		}
		if strings.TrimSpace(task.Task) == "" {
			return nil, fmt.Errorf("第 %d 个任务的 task 不能为空", i+1)
		}
		batch[i] = llm.SubagentDispatchTask{Agent: def.Name, SubagentTask: llm.SubagentTask{
			Task: task.Task, Context: task.Context, Files: task.Files, ResumeRunID: task.ResumeRunID,
		}}
	}
	return batch, nil
}

// SubAgentTool returns admission tickets in input order. Completion is delivered
// separately by the session that accepted the work.
func SubAgentTool(dispatcher subagentDispatcher) Tool {
	return Tool{
		name:        llm.SubagentToolName,
		description: subagentDescription(),
		parameter:   subagentParameters(),
		executeContext: func(ctx context.Context, args string) (string, error) {
			if dispatcher == nil {
				return "", llm.ErrSubagentUnavailable
			}
			tasks, err := parseSubagentArgs(args)
			if err != nil {
				return "", err
			}
			runCtx, _ := llm.RunContextFromContext(ctx)
			if routeErr := dispatcher.SubagentRouteError(runCtx); routeErr != nil {
				return "", fmt.Errorf("当前会话未启用子Agent，请不要再调用 use_subagent，直接自行完成任务: %w", routeErr)
			}
			tickets, err := dispatcher.DispatchSubagents(ctx, tasks)
			if err != nil {
				return "", err
			}
			out, err := json.Marshal(struct {
				Accepted []llm.SubagentTicket `json:"accepted"`
			}{Accepted: tickets})
			return string(out), err
		},
	}
}
