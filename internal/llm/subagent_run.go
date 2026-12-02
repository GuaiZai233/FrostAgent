package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

// SubagentToolName is the main-model tool that delegates to subagents.
const SubagentToolName = "use_subagent"

const (
	// DefaultSubagentMaxIterations caps model calls in one subagent run when
	// neither the definition nor the instance sets a limit.
	DefaultSubagentMaxIterations = 12
	// DefaultSubagentRunTimeout bounds the wall time of one subagent run.
	DefaultSubagentRunTimeout = 10 * time.Minute
	// SubagentReportLimit caps the final report returned to the main model.
	// Full artifacts stay in the sandbox.
	SubagentReportLimit = 16 << 10

	subagentWorkRoot = "/sandbox/subagents"
	// Subagent status values reported to the main model.
	SubagentStatusOK      = "ok"
	SubagentStatusPartial = "partial"
	SubagentStatusFailed  = "failed"
)

// sandboxToolNames are the tools that need a working sandbox. They are
// withheld from a run when the sandbox is unavailable.
var sandboxToolNames = map[string]bool{
	subagent.ToolExecuteCommand: true,
	subagent.ToolReadFile:       true,
	subagent.ToolWriteFile:      true,
}

// ErrSubagentUnavailable reports that this instance has no subagent provider.
var ErrSubagentUnavailable = errors.New("subagent provider is not configured")

// SubagentTask is one delegated task.
type SubagentTask struct {
	Task    string
	Context string
	// Files lists sandbox paths the subagent should look at.
	Files []string
	// ResumeRunID continues an earlier run of the same subagent in this
	// session instead of starting a new one.
	ResumeRunID string
}

// SubagentStep records one tool call made by a subagent.
type SubagentStep struct {
	Tool     string `json:"tool"`
	OK       bool   `json:"ok"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SubagentReport is what the main model receives for one task.
type SubagentReport struct {
	RunID       string         `json:"run_id,omitempty"`
	Agent       string         `json:"agent"`
	Status      string         `json:"status"`
	Report      string         `json:"report"`
	WorkDir     string         `json:"work_dir,omitempty"`
	Iterations  int            `json:"iterations"`
	Steps       []SubagentStep `json:"steps,omitempty"`
	TotalTokens int            `json:"total_tokens,omitempty"`
	// Resumable tells the main model it may pass RunID as resume_run_id.
	Resumable bool `json:"resumable,omitempty"`
}

// SubagentRouteError reports why subagents cannot run for this request, or
// nil when they can. The main loop hides use_subagent when it is non-nil.
func (e *Engine) SubagentRouteError(runCtx RunContext) error {
	if e == nil || e.SubagentProvider == nil {
		return ErrSubagentUnavailable
	}
	if e.ModelRouter == nil {
		return nil
	}
	_, err := e.subagentRouteSnapshot(runCtx).Resolve(modelrouter.WorkloadSubagent, runCtx.RouteScope)
	return err
}

func (e *Engine) subagentRouteSnapshot(runCtx RunContext) *modelrouter.Snapshot {
	if runCtx.RouteSnapshot != nil {
		return runCtx.RouteSnapshot
	}
	return e.ModelRouter.Snapshot()
}

// subagentModel returns the upstream model name used to price subagent calls.
func (e *Engine) subagentModel(runCtx RunContext) (string, error) {
	if e.SubagentProvider == nil {
		return "", ErrSubagentUnavailable
	}
	if e.ModelRouter == nil {
		return e.ModelName, nil
	}
	target, err := e.subagentRouteSnapshot(runCtx).Resolve(modelrouter.WorkloadSubagent, runCtx.RouteScope)
	if err != nil {
		return "", err
	}
	return target.UpstreamModel, nil
}

func (e *Engine) subagentMaxIterations(def subagent.Definition) int {
	if e.SubagentMaxIterations > 0 {
		return e.SubagentMaxIterations
	}
	if def.MaxIterations > 0 {
		return def.MaxIterations
	}
	return DefaultSubagentMaxIterations
}

func (e *Engine) subagentRunTimeout() time.Duration {
	if e.SubagentRunTimeout > 0 {
		return e.SubagentRunTimeout
	}
	return DefaultSubagentRunTimeout
}

func newSubagentRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("sa_%x", time.Now().UnixNano())
	}
	return "sa_" + hex.EncodeToString(b[:])
}

// prepareSubagentWorkDir creates the run's work directory. It doubles as the
// sandbox availability probe: false means the run gets no sandbox tools.
func (e *Engine) prepareSubagentWorkDir(ctx context.Context, runCtx RunContext, workDir string) bool {
	if e.SandboxBackend == nil || strings.TrimSpace(runCtx.SessionID) == "" {
		return false
	}
	result, err := e.SandboxBackend.Exec(ctx, sandbox.ExecRequest{
		SessionID: runCtx.SessionID,
		Command:   "mkdir -p '" + workDir + "'",
		Cwd:       "/sandbox",
		Timeout:   30 * time.Second,
	})
	if err != nil {
		if !errors.Is(err, sandbox.ErrSandboxDisabled) && ctx.Err() == nil {
			e.Log().Warn(logs.TOOL, fmt.Sprintf("子Agent工作目录创建失败，本次运行不提供沙箱工具: %v", err))
		}
		return false
	}
	if result.ExitCode != nil && *result.ExitCode != 0 {
		e.Log().Warn(logs.TOOL, fmt.Sprintf("子Agent工作目录创建失败 (exit %d)，本次运行不提供沙箱工具", *result.ExitCode))
		return false
	}
	return true
}

// subagentTools resolves the definition's tool whitelist. Subagent-only tools
// come from SubagentTools; shared tools go through the main registry so that
// instance-level disables still apply.
func (e *Engine) subagentTools(def subagent.Definition, runCtx RunContext, sandboxReady bool) ([]core.Tool, map[string]ToolExecutor) {
	executors := make(map[string]ToolExecutor)
	var defs []core.Tool
	for _, name := range def.Tools {
		if sandboxToolNames[name] && !sandboxReady {
			continue
		}
		if tempChatToolBlocked(name, runCtx.TempChat) {
			continue
		}
		tool, ok := e.SubagentTools[name]
		if ok {
			if availability, has := tool.(interface{ IsEnabled() bool }); has && !availability.IsEnabled() {
				continue
			}
		} else if tool, ok = e.findToolExecutor(name); !ok {
			continue
		}
		if _, dup := executors[name]; dup {
			continue
		}
		executors[name] = tool
		defs = append(defs, core.Tool{Name: tool.Name(), Description: tool.Description(), Parameters: tool.Parameters()})
	}
	return defs, executors
}

func subagentRunFacts(runID, workDir string, sandboxReady bool, maxIterations int) string {
	var b strings.Builder
	b.WriteString("\n\n运行信息：\n")
	fmt.Fprintf(&b, "- 运行 ID：%s\n", runID)
	if sandboxReady {
		fmt.Fprintf(&b, "- 专属工作目录：%s（已创建）。execute_command 请把 cwd 设为它。\n", workDir)
		b.WriteString("- 可能有其他子Agent与你并行使用同一个沙箱，只在自己的工作目录里写文件。\n")
	}
	fmt.Fprintf(&b, "- 步数预算：最多 %d 次模型调用（含最后的汇报）。\n", maxIterations)
	return b.String()
}

func subagentTaskMessage(task SubagentTask, resumed bool) string {
	var b strings.Builder
	if resumed {
		b.WriteString("主Agent追加了指示，请在之前工作的基础上继续：\n")
	} else {
		b.WriteString("任务：\n")
	}
	b.WriteString(strings.TrimSpace(task.Task))
	if c := strings.TrimSpace(task.Context); c != "" {
		b.WriteString("\n\n补充上下文：\n")
		b.WriteString(c)
	}
	if len(task.Files) > 0 {
		b.WriteString("\n\n相关文件：")
		for _, f := range task.Files {
			if f = strings.TrimSpace(f); f != "" {
				b.WriteString("\n- ")
				b.WriteString(f)
			}
		}
	}
	return b.String()
}

const subagentFinalTurnNotice = "【运行时提示】步数预算已用完，不能再调用工具。请立即按约定格式汇报当前进展，并在“遗留问题”里写明未完成的部分。"

func messageText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []core.ContentPart:
		var parts []string
		for _, part := range v {
			if part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}

// truncateUTF8 cuts s to at most limit bytes on a rune boundary and appends
// suffix when anything was removed.
func truncateUTF8(s string, limit int, suffix string) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// RunSubagent runs one subagent task to completion inside the caller's run.
// Model calls are billed and tool calls pass the same security gates as the
// main loop. The returned error is non-nil only when the parent run was
// canceled; every other failure is described in the report.
func (e *Engine) RunSubagent(parent context.Context, def subagent.Definition, task SubagentTask) (SubagentReport, error) {
	runCtx, hasRunCtx := RunContextFromContext(parent)
	report := SubagentReport{Agent: def.Name}
	fail := func(format string, args ...any) (SubagentReport, error) {
		report.Status = SubagentStatusFailed
		report.Report = fmt.Sprintf(format, args...)
		return report, nil
	}
	if strings.TrimSpace(task.Task) == "" {
		return fail("task 不能为空")
	}
	model, err := e.subagentModel(runCtx)
	if err != nil {
		if errors.Is(err, modelrouter.ErrDisabled) || errors.Is(err, ErrSubagentUnavailable) {
			return fail("当前会话未启用子Agent模型，请不要再调用 use_subagent，直接自行完成任务。")
		}
		return fail("子Agent模型路由不可用：%v", err)
	}

	storable := hasRunCtx && strings.TrimSpace(runCtx.SessionID) != "" && !runCtx.Mock && runCtx.TempChat == nil
	var messages []core.ChatMessage
	resumed := strings.TrimSpace(task.ResumeRunID) != ""
	if resumed {
		if !storable {
			return fail("当前会话不支持继续子Agent运行，请重新发起任务。")
		}
		saved, ok := e.subagentRuns.take(runCtx.SessionID, runCtx.ActorUserID, strings.TrimSpace(task.ResumeRunID), def.Name, time.Now())
		if !ok {
			return fail("找不到可继续的子Agent运行 %s（可能已过期、已被继续过、属于其他用户或其他子Agent），请重新发起任务。", strings.TrimSpace(task.ResumeRunID))
		}
		report.RunID, report.WorkDir = saved.runID, saved.workDir
		messages = saved.messages
	} else {
		report.RunID = newSubagentRunID()
		report.WorkDir = subagentWorkRoot + "/" + report.RunID
	}

	ctx, cancel := context.WithTimeout(parent, e.subagentRunTimeout())
	defer cancel()

	sandboxReady := e.prepareSubagentWorkDir(ctx, runCtx, report.WorkDir)
	if !sandboxReady {
		report.WorkDir = ""
	}
	tools, executors := e.subagentTools(def, runCtx, sandboxReady)
	maxIterations := e.subagentMaxIterations(def)
	if !resumed {
		prompt := def.SystemPrompt
		if !sandboxReady {
			prompt = def.NoSandboxPrompt
		}
		messages = []core.ChatMessage{{Role: core.RoleSystem, Content: prompt + subagentRunFacts(report.RunID, report.WorkDir, sandboxReady, maxIterations)}}
	}
	messages = append(messages, core.ChatMessage{Role: core.RoleUser, Content: subagentTaskMessage(task, resumed)})

	e.Log().InfoWithConsoleSummary(logs.TOOL,
		fmt.Sprintf("【子Agent开始】agent=%s run=%s resumed=%t sandbox=%t tools=%d", def.Name, report.RunID, resumed, sandboxReady, len(tools)),
		"【子Agent开始】"+def.Name, runCtx.SessionID)

	billingActive := e.billingEnabledFor(runCtx, hasRunCtx)
	var callBilling *BillingRunState
	if billingActive {
		callBilling = runCtx.Billing
	}
	lastText := ""
	finished := false
	partial := false
	keep := true

loop:
	for i := 0; i < maxIterations; i++ {
		if runCanceled(parent) {
			return report, context.Canceled
		}
		if ctx.Err() != nil {
			partial = true
			break
		}
		if err := e.securityAccess(runCtx); err != nil {
			keep = false
			report.Status = SubagentStatusFailed
			report.Report = "安全控制已阻止本次子Agent运行。"
			finished = true
			break
		}
		if e.subagentEpochStale(runCtx) {
			return report, context.Canceled
		}

		finalTurn := i == maxIterations-1 && len(tools) > 0
		reqMsgs, reqTools := messages, tools
		if finalTurn {
			reqMsgs = append(append([]core.ChatMessage(nil), messages...), core.ChatMessage{Role: core.RoleUser, Content: subagentFinalTurnNotice})
			reqTools = nil
		}

		var reservationID string
		if billingActive {
			reservation, err := e.reserveLLMCall(runCtx, model, reqMsgs, reqTools, fmt.Sprintf("subagent %s %s step %d", def.Name, report.RunID, i+1))
			if err != nil {
				e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID)
				report.Status, report.Report = SubagentStatusFailed, "计费服务暂时不可用，子Agent已停止。"
				finished = true
				break
			}
			if reservation.Insufficient {
				report.Status = SubagentStatusFailed
				report.Report = "余额不足，子Agent已停止：" + billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
				finished = true
				break
			}
			reservationID = reservation.ID
		}

		chatReq := core.ChatRequest{
			Model:       model,
			Messages:    reqMsgs,
			Tools:       reqTools,
			MaxTokens:   e.BillingConfig.MaxOutputTokens,
			Route:       core.RouteContext{Platform: runCtx.RouteScope.Platform, GroupID: runCtx.RouteScope.GroupID},
			TraceID:     runCtx.SessionID,
			UsageModule: string(modelrouter.WorkloadSubagent),
		}
		resp, err, commitErr := e.chatAndSettle(ctx, e.SubagentProvider, chatReq, reservationID, callBilling)
		report.Iterations = i + 1
		if err != nil {
			if runCanceled(parent) {
				return report, context.Canceled
			}
			if ctx.Err() != nil {
				partial = true
				break
			}
			e.Log().ReportError(logs.LLM_RESPONSE, "子Agent模型调用失败："+llmErrorType(err), err, runCtx.SessionID)
			report.Status = SubagentStatusFailed
			report.Report = "子Agent模型调用失败：" + llmErrorType(err)
			if lastText != "" {
				report.Report += "\n\n此前的进展：\n" + lastText
			}
			finished = true
			break
		}
		if resp.Usage != nil {
			report.TotalTokens += resp.Usage.TotalTokens
		}
		assistant := resp.Message
		assistant.Role = core.RoleAssistant
		messages = append(messages, assistant)
		if text := strings.TrimSpace(messageText(assistant.Content)); text != "" {
			lastText = text
		}
		if commitErr != nil && len(assistant.ToolCalls) > 0 {
			messages = appendSkippedToolResults(messages, assistant.ToolCalls, 0, "未执行：计费结算失败。")
			report.Status, report.Report = SubagentStatusFailed, "计费结算失败，子Agent已停止。"
			finished = true
			break
		}
		if len(assistant.ToolCalls) == 0 || finalTurn {
			if len(assistant.ToolCalls) > 0 {
				messages = appendSkippedToolResults(messages, assistant.ToolCalls, 0, "未执行：步数预算已用完。")
			}
			report.Status = SubagentStatusOK
			if finalTurn {
				report.Status = SubagentStatusPartial
			}
			report.Report = lastText
			finished = true
			break
		}
		for idx, tc := range assistant.ToolCalls {
			if runCanceled(parent) {
				return report, context.Canceled
			}
			if ctx.Err() != nil {
				messages = appendSkippedToolResults(messages, assistant.ToolCalls, idx, "未执行：子Agent运行超时。")
				partial = true
				break loop
			}
			content, step := e.runSubagentTool(ctx, runCtx, executors, tc)
			report.Steps = append(report.Steps, step)
			messages = append(messages, core.ChatMessage{Role: core.RoleTool, Content: content, ToolCallID: tc.ID})
		}
	}
	if runCanceled(parent) {
		return report, context.Canceled
	}
	if !finished {
		// Out of time or out of iterations without a final answer.
		report.Status = SubagentStatusPartial
		reason := "子Agent用完了步数预算"
		if partial {
			reason = fmt.Sprintf("子Agent运行超时（上限 %s）", e.subagentRunTimeout())
		}
		if lastText != "" {
			report.Report = reason + "，以下是最后一次进展：\n" + lastText
		} else {
			report.Report = reason + "，尚未给出汇报。可查看 steps 和工作目录了解已完成的操作。"
		}
	}
	if strings.TrimSpace(report.Report) == "" {
		report.Report = "（子Agent没有给出文字汇报）"
	}
	report.Report = truncateUTF8(report.Report, SubagentReportLimit, "\n...(子Agent汇报过长，已截断；完整产物请查看工作目录)")
	if keep && storable {
		report.Resumable = e.subagentRuns.put(runCtx.SessionID, subagentSavedRun{
			runID:    report.RunID,
			agent:    def.Name,
			owner:    runCtx.ActorUserID,
			workDir:  report.WorkDir,
			messages: messages,
		}, time.Now())
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL,
		fmt.Sprintf("【子Agent结束】agent=%s run=%s status=%s iterations=%d steps=%d tokens=%d", def.Name, report.RunID, report.Status, report.Iterations, len(report.Steps), report.TotalTokens),
		"【子Agent结束】"+def.Name+" "+report.Status, runCtx.SessionID)
	return report, nil
}

// appendSkippedToolResults answers every call from index start on, so a
// stored transcript never ends with unanswered tool calls.
func appendSkippedToolResults(messages []core.ChatMessage, calls []core.ToolCall, start int, content string) []core.ChatMessage {
	for _, call := range calls[start:] {
		messages = append(messages, core.ChatMessage{Role: core.RoleTool, Content: content, ToolCallID: call.ID})
	}
	return messages
}

func (e *Engine) subagentEpochStale(runCtx RunContext) bool {
	if runCtx.SessionID == "" || runCtx.Epoch == 0 || e.SessionManager == nil {
		return false
	}
	if sessCore, ok := e.SessionManager.Get(runCtx.SessionID); ok {
		if sess, isSess := sessCore.(*SessionContext); isSess && sess.Epoch() != runCtx.Epoch {
			return true
		}
	}
	return false
}

// runSubagentTool executes one subagent tool call with the main loop's
// argument and result security checks and output cap.
func (e *Engine) runSubagentTool(ctx context.Context, runCtx RunContext, executors map[string]ToolExecutor, tc core.ToolCall) (string, SubagentStep) {
	name := tc.Function.Name
	step := SubagentStep{Tool: name}
	tool, ok := executors[name]
	if !ok {
		step.Error = "tool not available"
		return fmt.Sprintf("工具 %s 不存在或子Agent无权使用。可用工具：%s", name, strings.Join(executorNames(executors), ", ")), step
	}
	if blocked, decision := e.securityEvaluate(runCtx, security.StageToolArgument, security.SourceToolArgument, tc.Function.Arguments, name); blocked || decision.Action == security.WatchdogFilter {
		step.Error = "blocked by security review"
		if decision.IsFailure {
			return security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，该工具调用已被阻止", decision, runCtx.SessionID), step
		}
		return security.ReportRejection(e.Log(), "安全审查拦截：该工具调用已被阻止", decision, runCtx.SessionID), step
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL, "【子Agent】"+formatToolCallLog(name, tc.Function.Arguments), "【子Agent调用工具】"+name, runCtx.SessionID)

	execution, err := executeInterruptibleTool(ctx, tool, ToolCall{ID: tc.ID, Type: tc.Type, Function: ToolCallFunction{Name: name, Arguments: tc.Function.Arguments}})
	var content string
	if err != nil {
		step.Error = truncateUTF8(err.Error(), 200, "...")
		content = "工具执行失败：" + err.Error()
	} else {
		step.OK = true
		content = execution.Content
		if name == subagent.ToolExecuteCommand {
			var out struct {
				ExitCode *int `json:"exit_code"`
				TimedOut bool `json:"timed_out"`
			}
			if json.Unmarshal([]byte(content), &out) == nil {
				step.ExitCode = out.ExitCode
				step.OK = !out.TimedOut && (out.ExitCode == nil || *out.ExitCode == 0)
			}
		}
	}
	if len(content) > MaxToolOutputBytes {
		content = truncateUTF8(content, MaxToolOutputBytes, "\n...(工具输出过长，已截断)")
	}
	if blocked, decision := e.securityEvaluate(runCtx, security.StageToolResult, security.SourceToolResult, content, name); blocked || decision.Action == security.WatchdogFilter {
		step.OK = false
		step.Error = "result isolated by security review"
		switch {
		case decision.IsFailure:
			content = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，外部工具结果已隔离", decision, runCtx.SessionID)
		case decision.Action == security.WatchdogFilter && decision.SanitizedContent != "":
			content = decision.SanitizedContent
			step.Error = "result sanitized by security review"
		default:
			content = security.ReportRejection(e.Log(), "安全审查拦截：外部工具结果已隔离", decision, runCtx.SessionID)
		}
	} else if decision.Action == security.WatchdogWarn && decision.WarningNotice != "" {
		content += "\n" + WrapRuntimeGuidance(decision.WarningNotice)
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL, "【子Agent】"+formatToolResultLog(name, content), "【子Agent工具结果】...", runCtx.SessionID)
	return content, step
}

func executorNames(executors map[string]ToolExecutor) []string {
	names := make([]string, 0, len(executors))
	for name := range executors {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// withoutUnavailableSubagentTool hides use_subagent when the subagent
// workload cannot run for this request, so the model does not waste a round
// calling a tool that can only fail.
func (e *Engine) withoutUnavailableSubagentTool(tools []core.Tool, runCtx RunContext) []core.Tool {
	idx := -1
	for i, tool := range tools {
		if tool.Name == SubagentToolName {
			idx = i
			break
		}
	}
	if idx < 0 || e.SubagentRouteError(runCtx) == nil {
		return tools
	}
	return append(append([]core.Tool(nil), tools[:idx]...), tools[idx+1:]...)
}
