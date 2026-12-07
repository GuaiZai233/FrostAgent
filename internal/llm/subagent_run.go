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
	"sync"
	"sync/atomic"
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
	// SecurityNotice is trusted, request-local metadata for the completion turn;
	// it is never part of the model-authored report or its tool-result JSON.
	SecurityNotice string `json:"-"`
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

// ReportSubagentFailure logs an internal subagent failure, such as a
// recovered panic, and returns a log reference that is safe to show the main
// model.
func (e *Engine) ReportSubagentFailure(runCtx RunContext, err error) string {
	return e.Log().ReportError(logs.TOOL, "子Agent内部错误", err, runCtx.SessionID)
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

// subagentWorkDir is the work directory of a run. It is always derived from
// the run ID so a resumed run cannot be pointed somewhere else.
func subagentWorkDir(runID string) string {
	return subagentWorkRoot + "/" + runID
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
	if result.TimedOut || result.ExitCode == nil || *result.ExitCode != 0 {
		e.Log().Warn(logs.TOOL, fmt.Sprintf("子Agent工作目录创建失败 (exit=%v timed_out=%t)，本次运行不提供沙箱工具", formatExitCode(result.ExitCode), result.TimedOut))
		return false
	}
	return true
}

// calledProvider records that the provider was actually invoked: the settle
// worker may decline to call it (for example after cancellation).
type calledProvider struct {
	core.LLMProvider
	admission *providerAdmission
}

func (p calledProvider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	if !p.admission.admit() {
		return nil, context.Canceled
	}
	return p.LLMProvider.Chat(ctx, req)
}

// providerAdmission makes "the provider was invoked" and "the claimed
// checkpoint was given back" mutually exclusive: once the run closes it, a
// late worker can no longer start a provider call with the abandoned
// follow-up.
type providerAdmission struct {
	mu     sync.Mutex
	called bool
	closed bool
}

func (a *providerAdmission) admit() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.called = true
	return true
}

// close stops further admissions and reports whether the provider was invoked.
func (a *providerAdmission) close() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	return a.called
}

// subagentAccess checks admission within the run deadline.
func (e *Engine) subagentAccess(ctx context.Context, runCtx RunContext) error {
	return e.securityAccessContext(ctx, runCtx)
}

// probeSubagentSandbox runs prepareSubagentWorkDir without letting a backend
// that ignores cancellation (for example one waiting on a provisioning lock)
// hold the run past its deadline. After the deadline the probe's result is
// ignored and the run gets no sandbox.
func (e *Engine) probeSubagentSandbox(ctx context.Context, runCtx RunContext, workDir string) bool {
	done := make(chan bool, 1)
	go func() {
		// A panicking backend must not take the process down from a goroutine
		// the task worker's recovery cannot see.
		defer func() {
			if r := recover(); r != nil {
				e.Log().Error(logs.TOOL, fmt.Sprintf("子Agent沙箱探测 panic: %v", r))
				done <- false
			}
		}()
		done <- e.prepareSubagentWorkDir(ctx, runCtx, workDir)
	}()
	select {
	case ready := <-done:
		return ready
	case <-ctx.Done():
		return false
	}
}

func formatExitCode(code *int) string {
	if code == nil {
		return "none"
	}
	return fmt.Sprint(*code)
}

// subagentTools resolves the definition's tool whitelist as it stands now.
// Subagent-only tools come from SubagentTools; shared tools go through the
// main registry so that instance-level disables still apply. Runs call it
// again before every model call and tool dispatch, so a tool disabled
// mid-run stops being offered and executed.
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
		if _, dup := executors[name]; dup {
			continue
		}
		tool, ok := e.subagentToolExecutor(name)
		if !ok {
			continue
		}
		executors[name] = tool
		defs = append(defs, core.Tool{Name: tool.Name(), Description: tool.Description(), Parameters: tool.Parameters()})
	}
	return defs, executors
}

// subagentToolExecutor resolves one tool. The instance-level DISABLED_TOOLS
// switch applies to subagent-only tools as well as shared ones.
func (e *Engine) subagentToolExecutor(name string) (ToolExecutor, bool) {
	tool, ok := e.SubagentTools[name]
	if !ok {
		return e.findToolExecutor(name)
	}
	if !e.ToolEnabled(name) {
		return nil, false
	}
	if availability, has := tool.(interface{ IsEnabled() bool }); has && !availability.IsEnabled() {
		return nil, false
	}
	return tool, true
}

// subagentToolsSupported reports whether the subagent route accepts tool
// definitions. A route whose capabilities are known and omit "tools" runs in
// text-only mode; unknown capabilities are treated like the dialogue loop
// treats them, which always offers tools.
func (e *Engine) subagentToolsSupported(runCtx RunContext) bool {
	if e.ModelRouter == nil {
		return true
	}
	target, err := e.subagentRouteSnapshot(runCtx).Resolve(modelrouter.WorkloadSubagent, runCtx.RouteScope)
	if err != nil || len(target.Capabilities) == 0 {
		return true
	}
	return target.HasCapability("tools")
}

func subagentRunFacts(runID, workDir string, sandboxReady bool, maxIterations int) string {
	var b strings.Builder
	b.WriteString("\n\n运行信息：\n")
	fmt.Fprintf(&b, "- 运行 ID：%s\n", runID)
	if sandboxReady {
		fmt.Fprintf(&b, "- 专属工作目录：%s（已创建）。execute_command 请把 cwd 设为它。\n", workDir)
		b.WriteString("- 可能有其他子Agent与你并行使用同一个沙箱，只在自己的工作目录里写文件。\n")
	} else {
		b.WriteString("- 本次运行没有可用的沙箱，不能读写文件或执行命令。\n")
	}
	fmt.Fprintf(&b, "- 步数预算：最多 %d 次模型调用（含最后的汇报）。\n", maxIterations)
	return b.String()
}

// subagentSystemMessage builds the system message for the current attempt.
// Resumed runs get a fresh one too, so sandbox availability and the budget
// always describe this attempt rather than the one that was saved.
func subagentSystemMessage(def subagent.Definition, runID, workDir string, sandboxReady bool, maxIterations int) core.ChatMessage {
	prompt := def.SystemPrompt
	if !sandboxReady {
		prompt = def.NoSandboxPrompt
	}
	return core.ChatMessage{Role: core.RoleSystem, Content: prompt + subagentRunFacts(runID, workDir, sandboxReady, maxIterations)}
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
			if strings.TrimSpace(f) != "" {
				b.WriteString("\n- ")
				b.WriteString(f)
			}
		}
	}
	return b.String()
}

const subagentFinalTurnNotice = "【运行时提示】步数预算已用完，不能再调用工具。请立即按约定格式汇报当前进展，并在“遗留问题”里写明未完成的部分。"

const (
	subagentCallNotStarted = "未执行：子Agent运行被中断，该工具没有启动。"
	subagentCallUnknown    = "Interrupted while executing: outcome unknown. Side effects may already have occurred. Do not repeat this operation automatically; verify its status first."
	// subagentTruncatedCallsSkipped answers every call of a reply that hit
	// the output token limit.
	subagentTruncatedCallsSkipped = "未执行：上一条回复达到了模型输出长度上限，工具调用可能不完整，本批调用均未执行。请缩小单次输出（例如分多次写入文件）后重新调用。"
	subagentMalformedCallsSkipped = "未执行：上一批工具调用包含缺失或重复的调用 ID，本批调用均未执行。请重新发起工具调用。"
)

// errSubagentToolUnavailable reports that a tool was disabled after its
// arguments were reviewed but before it started.
var errSubagentToolUnavailable = errors.New("subagent tool became unavailable before it started")

// errSubagentAccessRevoked reports that security control locked the principal
// after the arguments were reviewed but before the tool started.
// errSubagentSealed means the run's checkpoint was already saved.
var errSubagentSealed = errors.New("subagent run was interrupted before the tool started")

var errSubagentAccessRevoked = errors.New("subagent access revoked before the tool started")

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

// sessionEpoch returns the current epoch of a session, or 0 when unknown.
func (e *Engine) sessionEpoch(sessionID string) uint64 {
	if sessionID == "" || e.SessionManager == nil {
		return 0
	}
	if sessCore, ok := e.SessionManager.Get(sessionID); ok {
		if sess, isSess := sessCore.(*SessionContext); isSess {
			return sess.Epoch()
		}
	}
	return 0
}

// RunSubagent runs one subagent task to completion inside the caller's run.
// Model calls are billed and tool calls pass the same security gates and
// tool history as the main loop. The returned error is non-nil only when the
// parent run was canceled; every other failure is described in the report.
func (e *Engine) RunSubagent(parent context.Context, def subagent.Definition, task SubagentTask) (report SubagentReport, retErr error) {
	runCtx, hasRunCtx := RunContextFromContext(parent)
	report = SubagentReport{Agent: def.Name}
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
	// The epoch is read once: a checkpoint is stamped with the epoch the run
	// started in, so a reset at any later point leaves it unresumable.
	// Admission comes first: a delegation queued behind others may start after
	// the principal was locked, and it must not consume a saved checkpoint.
	if runCanceled(parent) || e.subagentEpochStale(runCtx) {
		return report, context.Canceled
	}
	ctx, cancel := context.WithTimeout(parent, e.subagentRunTimeout())
	defer cancel()
	originEpoch := e.sessionEpoch(runCtx.SessionID)
	storeKey := subagentRunKey{session: runCtx.SessionID, owner: runCtx.ActorUserID, agent: def.Name,
		epoch: originEpoch, lifetime: runCtx.subagentLifetime.epoch,
	}
	if err := e.subagentAccess(ctx, runCtx); err != nil {
		if ctx.Err() != nil && !runCanceled(parent) {
			return fail("子Agent运行超时，安全控制检查未能完成。")
		}
		return fail("安全控制已阻止本次子Agent运行。")
	}
	var messages []core.ChatMessage
	resumeID := strings.TrimSpace(task.ResumeRunID)
	// claimed is the checkpoint this run took; it goes back untouched when the
	// run ends before the model was ever called with the follow-up.
	var claimed *subagentSavedRun
	admission := &providerAdmission{}
	resumed := resumeID != ""
	// Security warnings reach the model as a request-local system message, as
	// in the dialogue loop; they are never written into the transcript. A
	// checkpoint keeps its warnings so a resumed run still sees them next to
	// the content they refer to.
	notices := RunContext{SecurityNotice: runCtx.SecurityNotice}
	warn := func(notice string) {
		mergeSecurityNotice(&notices, notice)
		if strings.Contains(notice, security.MediumRiskWarningNotice) {
			report.SecurityNotice = security.MediumRiskWarningNotice
		}
	}
	warn(runCtx.SecurityNotice)
	if resumed {
		if !storable {
			return fail("当前会话不支持继续子Agent运行，请重新发起任务。")
		}
		// The checkpoint is taken and the run registered as active under one
		// lock, so concurrent "latest" requests cannot each pick a run.
		saved, release, outcome := e.subagentRuns.resume(storeKey, resumeID, time.Now())
		switch outcome {
		case subagentResumeBusy:
			// An interrupted run may still be saving its checkpoint; picking
			// an older run now would apply the follow-up to the wrong task.
			return fail("该子Agent还有一次运行正在收尾，请稍后再用 latest 继续，或改用具体的 run_id。")
		case subagentResumeMissing:
			return fail("找不到可继续的子Agent运行 %s（可能已过期、已被继续过、会话已重置、属于其他用户或其他子Agent），请重新发起任务。", resumeID)
		}
		// Registered before the checkpoint defer, so it runs after the save.
		defer release()
		claimed = &saved
		if runCanceled(parent) || e.subagentEpochStale(runCtx) || e.sessionEpoch(runCtx.SessionID) != originEpoch {
			// Cancellation or a reset arrived during admission: the follow-up
			// never reached the model, so the checkpoint goes back untouched.
			e.subagentRuns.restore(saved, time.Now())
			return report, context.Canceled
		}
		report.RunID = saved.runID
		// A copy: the stored checkpoint stays untouched if it is given back.
		messages = append([]core.ChatMessage(nil), saved.messages...)
		warn(saved.notice)
	} else {
		report.RunID = newSubagentRunID()
		if storable {
			release := e.subagentRuns.begin(storeKey)
			defer release()
		}
	}

	// A text-only route gets neither tools nor a sandbox.
	toolsAllowed := e.subagentToolsSupported(runCtx)
	sandboxReady := toolsAllowed && e.probeSubagentSandbox(ctx, runCtx, subagentWorkDir(report.RunID))
	resolveTools := func() ([]core.Tool, map[string]ToolExecutor) {
		if !toolsAllowed {
			return nil, map[string]ToolExecutor{}
		}
		return e.subagentTools(def, runCtx, sandboxReady)
	}
	if sandboxReady {
		report.WorkDir = subagentWorkDir(report.RunID)
	}
	maxIterations := e.subagentMaxIterations(def)
	system := subagentSystemMessage(def, report.RunID, report.WorkDir, sandboxReady, maxIterations)
	if len(messages) > 0 && messages[0].Role == core.RoleSystem {
		messages[0] = system
	} else {
		messages = append([]core.ChatMessage{system}, messages...)
	}
	messages = append(messages, core.ChatMessage{Role: core.RoleUser, Content: subagentTaskMessage(task, resumed)})

	// The checkpoint is saved on every exit, including cancellation and
	// timeouts, so an interrupted continuation does not lose earlier work.
	// keep is cleared when the transcript must not be resumed.
	keep := storable
	var started subagentStarted
	// pendingFinal is the index of the final answer until the report review
	// clears it. An answer that was never reviewed (the run was interrupted or
	// the review ran out of time) is left out of the checkpoint, so a resume
	// cannot feed unreviewed content back to the model.
	pendingFinal, reportReviewed := -1, false
	defer func() {
		if e.subagentEpochStale(runCtx) || e.sessionEpoch(runCtx.SessionID) != originEpoch {
			return
		}
		// Any exit before the provider was actually invoked gives the claimed
		// checkpoint back untouched, whatever the reason (revocation, billing,
		// cancellation): the follow-up never reached the model.
		if claimed != nil && !admission.close() {
			report.Resumable = e.subagentRuns.restore(*claimed, time.Now())
			return
		}
		if !keep {
			if storable {
				e.subagentRuns.markUnsaved(storeKey)
			}
			return
		}
		if pendingFinal >= 0 && !reportReviewed {
			messages = messages[:pendingFinal]
		}
		messages = flattenRedactedBatches(closeSubagentToolCalls(messages, started.seal()))
		report.Resumable = e.subagentRuns.put(runCtx.SessionID, subagentSavedRun{
			runID:    report.RunID,
			agent:    def.Name,
			owner:    runCtx.ActorUserID,
			epoch:    originEpoch,
			lifetime: runCtx.subagentLifetime.epoch,
			messages: messages,
			notice:   notices.SecurityNotice,
		}, time.Now())
		if !report.Resumable {
			e.subagentRuns.markUnsaved(storeKey)
		}
	}()

	tools, _ := resolveTools()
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
	timedOut := false

loop:
	for i := 0; i < maxIterations; i++ {
		if runCanceled(parent) || e.subagentEpochStale(runCtx) {
			return report, context.Canceled
		}
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		if err := e.subagentAccess(ctx, runCtx); err != nil {
			if runCanceled(parent) {
				return report, context.Canceled
			}
			if ctx.Err() != nil {
				timedOut = true
				break
			}
			keep = false
			report.Status = SubagentStatusFailed
			report.Report = "安全控制已阻止本次子Agent运行。"
			finished = true
			break
		}

		tools, _ = resolveTools()
		finalTurn := i == maxIterations-1 && len(tools) > 0
		reqMsgs, toolChoice := withSecurityNotice(messages, notices.SecurityNotice), ""
		if finalTurn {
			reqMsgs = append(append([]core.ChatMessage(nil), reqMsgs...), core.ChatMessage{Role: core.RoleUser, Content: subagentFinalTurnNotice})
			// The definitions stay: endpoints such as Anthropic reject a
			// history with tool calls when no tools are declared. Providers
			// that ignore tool_choice may still call a tool; that call is
			// skipped below.
			toolChoice = "none"
		}
		reqTools := tools
		if len(reqTools) == 0 {
			// No tools are declared (all disabled, or a resumed run lost its
			// sandbox): strict endpoints reject native tool blocks then.
			reqMsgs = flattenToolHistory(reqMsgs)
		}

		contextTokens, err := billing.EstimateMessagesTokens(reqMsgs, reqTools)
		if err != nil {
			// Preserve the tool estimate when falling back to text-only message counts.
			toolTokens, _ := billing.EstimateMessagesTokens(nil, reqTools)
			contextTokens = billing.EstimateTokens(reqMsgs) + toolTokens
		}
		if contextTokens > MaxContextTokens {
			report.Status = SubagentStatusPartial
			report.Report = fmt.Sprintf("子Agent已用完上下文 token 预算（估算 %d，上限 %d）。", contextTokens, MaxContextTokens) +
				"如 resumable 为 true，可用 resume_run_id 尝试继续。若无法继续或再次超出预算，请根据已有进展发起新任务。"
			if lastText != "" {
				report.Report += "\n\n此前的进展：\n" + lastText
			}
			finished = true
			break
		}

		var reservationID string
		holdDone := func() {}
		if billingActive {
			var reservation llmReservation
			var err error
			reservation, holdDone, err = e.reserveSubagentCall(ctx, runCtx, model, reqMsgs, reqTools, fmt.Sprintf("subagent %s %s step %d", def.Name, report.RunID, i+1))
			if err != nil {
				holdDone()
				if runCanceled(parent) {
					return report, context.Canceled
				}
				if ctx.Err() != nil {
					timedOut = true
					break
				}
				e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID)
				report.Status, report.Report = SubagentStatusFailed, "计费服务暂时不可用，子Agent已停止。"
				finished = true
				break
			}
			if reservation.Insufficient {
				holdDone()
				report.Status = SubagentStatusFailed
				report.Report = "余额不足，子Agent已停止：" + billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
				finished = true
				break
			}
			reservationID = reservation.ID
			// The principal may have been locked while the reservation was
			// pending; no model call (and no charge) happens after that.
			if err := e.subagentAccess(ctx, runCtx); err != nil {
				e.releaseReservationAsync(reservationID, runCtx.Billing, billing.ReasonRequestCancelled)
				holdDone()
				if runCanceled(parent) {
					return report, context.Canceled
				}
				if ctx.Err() != nil {
					timedOut = true
					break
				}
				keep = false
				report.Status = SubagentStatusFailed
				report.Report = "安全控制已阻止本次子Agent运行。"
				finished = true
				break
			}
		}

		chatReq := core.ChatRequest{
			Model:         model,
			Messages:      reqMsgs,
			Tools:         reqTools,
			ToolChoice:    toolChoice,
			BoundedOutput: true,
			MaxTokens:     e.BillingConfig.MaxOutputTokens,
			Route:         core.RouteContext{Platform: runCtx.RouteScope.Platform, GroupID: runCtx.RouteScope.GroupID},
			TraceID:       runCtx.SessionID,
			UsageModule:   string(modelrouter.WorkloadSubagent),
		}
		resp, err, commitErr := e.chatAndSettle(ctx, calledProvider{LLMProvider: e.SubagentProvider, admission: admission}, chatReq, reservationID, callBilling)
		holdDone()
		report.Iterations = i + 1
		if err != nil {
			if runCanceled(parent) {
				return report, context.Canceled
			}
			if ctx.Err() != nil {
				timedOut = true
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
		// The answer is final when the request forced it or declared no tools:
		// either way its calls are never dispatched.
		forcedFinal := finalTurn || len(reqTools) == 0
		if commitErr != nil && len(assistant.ToolCalls) > 0 && !forcedFinal {
			// The run stops here without keeping an unreviewed reply.
			report.Status, report.Report = SubagentStatusFailed, "计费结算失败，子Agent已停止。"
			finished = true
			break
		}
		if hasMalformedSubagentCallIDs(assistant.ToolCalls) {
			// Rewriting IDs would either disagree with the provider's original
			// blocks or strip signatures needed to replay them. Reject the whole
			// batch before dispatch; neither the calls nor their state is saved.
			messages = append(messages, core.ChatMessage{Role: core.RoleUser, Content: subagentMalformedCallsSkipped})
			for _, tc := range assistant.ToolCalls {
				report.Steps = append(report.Steps, SubagentStep{Tool: tc.Function.Name, Error: "skipped: missing or duplicate tool call ID"})
			}
			continue
		}
		progress := lastText
		currentText := strings.TrimSpace(messageText(assistant.Content))
		if currentText != "" {
			lastText = currentText
		}
		if resp.OutputTruncated && len(assistant.ToolCalls) > 0 && !forcedFinal {
			// The output limit may have cut the batch short, so none of it runs.
			// Keep only the text and explain the skip in a user message.
			if currentText != "" {
				messages = append(messages, core.ChatMessage{Role: core.RoleAssistant, Content: currentText})
			}
			messages = append(messages, core.ChatMessage{Role: core.RoleUser, Content: subagentTruncatedCallsSkipped})
			for _, tc := range assistant.ToolCalls {
				report.Steps = append(report.Steps, SubagentStep{Tool: tc.Function.Name, Error: "skipped: output truncated"})
			}
			continue
		}
		messages = append(messages, assistant)
		if len(assistant.ToolCalls) == 0 || forcedFinal {
			pendingFinal = len(messages) - 1
			if len(assistant.ToolCalls) > 0 {
				// The skipped calls never ran and their arguments were never
				// reviewed: the checkpoint keeps only the reviewed text.
				messages[pendingFinal] = core.ChatMessage{Role: core.RoleAssistant, Content: currentText}
			}
			if currentText == "" {
				// Nothing to keep; and earlier narration is not a final report.
				messages, pendingFinal = messages[:pendingFinal], -1
				report.Status = SubagentStatusPartial
				report.Report = "子Agent没有给出最终汇报。"
				if progress != "" {
					report.Report += "以下是此前的进展：\n" + progress
				}
			} else {
				report.Status = SubagentStatusOK
				if finalTurn || resp.OutputTruncated {
					report.Status = SubagentStatusPartial
				}
				report.Report = currentText
				if resp.OutputTruncated {
					report.Report += "\n...(子Agent的回复达到了模型输出长度上限，内容可能不完整)"
				}
			}
			finished = true
			break
		}
		asstIdx := len(messages) - 1
		started.reset()
		for idx, tc := range assistant.ToolCalls {
			if runCanceled(parent) || e.subagentEpochStale(runCtx) {
				return report, context.Canceled
			}
			if ctx.Err() != nil {
				messages = appendSkippedToolResults(messages, assistant.ToolCalls, idx, "未执行：子Agent运行超时。")
				skipped := map[string]bool{}
				for _, call := range assistant.ToolCalls[idx:] {
					skipped[call.ID] = true
				}
				redactSubagentCalls(messages, asstIdx, skipped)
				timedOut = true
				break loop
			}
			// runSubagentTool re-resolves the tool before and after the
			// argument review, so a tool disabled while the model was
			// thinking or under review is not executed.
			content, step, fatal := e.runSubagentTool(ctx, runCtx, resolveTools, report.WorkDir, tc, func() bool { return started.mark(tc.ID) }, warn)
			if fatal != nil {
				if runCanceled(parent) {
					return report, context.Canceled
				}
				if ctx.Err() != nil {
					timedOut = true
					break loop
				}
				// Tool history storage failed: stop without a checkpoint, the
				// archive no longer matches the transcript.
				keep = false
				report.Steps = append(report.Steps, step)
				report.Status = SubagentStatusFailed
				report.Report = e.Log().ReportError(logs.TOOL, "子Agent已停止", fatal, runCtx.SessionID)
				finished = true
				break loop
			}
			report.Steps = append(report.Steps, step)
			messages = append(messages, core.ChatMessage{Role: core.RoleTool, Content: content, ToolCallID: tc.ID})
			if !started.has(tc.ID) {
				// The call never started (rejected, unavailable or refused at
				// the last check): its arguments must not return with a resume.
				redactSubagentCalls(messages, asstIdx, map[string]bool{tc.ID: true})
			}
		}
		// A batch holding a withheld call is kept as text, so no provider
		// needs signatures or native blocks for arguments that were removed.
		messages = flattenRedactedBatches(messages)
	}
	if runCanceled(parent) || e.subagentEpochStale(runCtx) {
		return report, context.Canceled
	}
	if !finished {
		// Out of time or out of iterations without a final answer.
		report.Status = SubagentStatusPartial
		reason := "子Agent用完了步数预算"
		if timedOut {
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
	// Gate the complete report: the checkpoint keeps the full assistant
	// message, so inspecting only the displayed prefix would let an unchecked
	// suffix back in on resume. The review is bounded by the run deadline, so
	// a slow classifier cannot hold a parallel slot past SUBAGENT_RUN_TIMEOUT.
	// A pass always counts (the classifier fails closed, so an expired
	// deadline never passes); a rejection only counts while the deadline holds,
	// otherwise it may just mean the review ran out of time.
	passed := e.gateSubagentReport(ctx, runCtx, &report, warn)
	if runCanceled(parent) {
		return report, context.Canceled
	}
	if passed || ctx.Err() == nil {
		reportReviewed = true
		if !passed {
			keep = false
		}
	}
	if !reportReviewed {
		// No time was left to review the report: return only fixed text.
		report.Status = SubagentStatusPartial
		report.Report = fmt.Sprintf("子Agent运行超时（上限 %s），汇报未能在时限内完成安全审查，已省略。可查看 steps 和工作目录了解已完成的操作。", e.subagentRunTimeout())
	}
	if len(report.Report) > SubagentReportLimit {
		report.Report = truncateUTF8(report.Report, SubagentReportLimit, SubagentTruncationNotice(report.WorkDir != "", keep && subagentCheckpointFits(messages)))
		if report.Status == SubagentStatusOK {
			report.Status = SubagentStatusPartial
		}
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL,
		fmt.Sprintf("【子Agent结束】agent=%s run=%s status=%s iterations=%d steps=%d tokens=%d", def.Name, report.RunID, report.Status, report.Iterations, len(report.Steps), report.TotalTokens),
		"【子Agent结束】"+def.Name+" "+report.Status, runCtx.SessionID)
	return report, nil
}

// reserveSubagentCall reserves one billed subagent call without stranding a
// hold on cancellation. The reservation request itself is not canceled (it is
// bounded by the billing timeout), so the billing service never creates a hold
// whose ID the run did not see. The run stops waiting when ctx ends; a
// reservation that arrives after that is released in the background.
func (e *Engine) reserveSubagentCall(ctx context.Context, runCtx RunContext, model string, msgs []core.ChatMessage, tools []core.Tool, label string) (llmReservation, func(), error) {
	type reserved struct {
		reservation llmReservation
		err         error
	}
	state := runCtx.Billing
	state.beginCall()
	done := make(chan reserved, 1)
	// claimed decides once who owns the result: the waiting run, or the
	// background release after the run gave up.
	var claimed atomic.Bool
	go func() {
		defer state.endCall()
		reservation, err := e.reserveLLMCall(context.WithoutCancel(ctx), runCtx, model, msgs, tools, label)
		if claimed.CompareAndSwap(false, true) {
			// The receiver owns a second count until it has registered the
			// hold with a release or settlement worker, so the ledger is never
			// idle while a known hold is outstanding.
			state.beginCall()
			done <- reserved{reservation, err}
			return
		}
		if err != nil || reservation.ID == "" {
			return
		}
		e.releaseReservation(reservation.ID, state, billing.ReasonRequestCancelled)
	}()
	handoff := func() func() {
		var once sync.Once
		return func() { once.Do(state.endCall) }
	}
	select {
	case value := <-done:
		return value.reservation, handoff(), value.err
	case <-ctx.Done():
		if claimed.CompareAndSwap(false, true) {
			return llmReservation{}, func() {}, ctx.Err()
		}
		// The result was already handed over; chatAndSettle releases it if
		// the run is canceled.
		value := <-done
		return value.reservation, handoff(), value.err
	}
}

// releaseReservationAsync returns an unused hold without keeping the caller
// (and its parallel slot) waiting. The release is tracked in the run's billing
// ledger, so the turn still waits for it before settling. A welcome grant has
// no hold to release.
func (e *Engine) releaseReservationAsync(reservationID string, state *BillingRunState, reason string) {
	if reservationID == "" {
		return
	}
	state.beginCall()
	go func() {
		defer state.endCall()
		e.releaseReservation(reservationID, state, reason)
	}()
}

// releaseReservation returns an unused hold to the user. The request is not
// bound to the run, which may already be canceled.
func (e *Engine) releaseReservation(reservationID string, state *BillingRunState, reason string) {
	bctx, cancel := context.WithTimeout(context.WithoutCancel(e.Context()), e.BillingConfig.Timeout)
	defer cancel()
	if released, err := e.BillingClient.ReleaseLLM(bctx, reservationID, reason); err != nil {
		e.Log().Error(logs.SYSTEM, fmt.Sprintf("释放预扣款失败 (%s): %v", reservationID, err))
	} else if released != nil {
		state.setBalance(released.BalanceMinor, false)
	}
}

// gateSubagentReport runs the final report through the tool result security
// check before it leaves the run. It returns false when the report was
// blocked or rewritten; such a run must not be checkpointed, because its
// transcript still holds the content the check rejected.
func (e *Engine) gateSubagentReport(ctx context.Context, runCtx RunContext, report *SubagentReport, warn func(string)) bool {
	blocked, decision := e.securityEvaluateContext(ctx, runCtx, security.StageToolResult, security.SourceToolResult, report.Report, SubagentToolName)
	if !blocked && decision.Action != security.WatchdogFilter {
		if decision.Action == security.WatchdogWarn {
			// Use only the runtime's fixed warning, never classifier reasoning,
			// sanitized content or report text, for a system-role message.
			report.SecurityNotice = security.MediumRiskWarningNotice
			warn(report.SecurityNotice)
		}
		return true
	}
	report.Status = SubagentStatusFailed
	switch {
	case decision.IsFailure:
		report.Report = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，子Agent汇报已隔离", decision, runCtx.SessionID)
	case decision.Action == security.WatchdogFilter && decision.SanitizedContent != "":
		// The report was rewritten, so it is no longer a complete result.
		report.Status = SubagentStatusPartial
		report.Report = decision.SanitizedContent
	default:
		report.Report = security.ReportRejection(e.Log(), "安全审查拦截：子Agent汇报已隔离", decision, runCtx.SessionID)
	}
	return false
}

// appendSkippedToolResults answers every call from index start on, so a
// stored transcript never ends with unanswered tool calls.
func appendSkippedToolResults(messages []core.ChatMessage, calls []core.ToolCall, start int, content string) []core.ChatMessage {
	for _, call := range calls[start:] {
		messages = append(messages, core.ChatMessage{Role: core.RoleTool, Content: content, ToolCallID: call.ID})
	}
	return messages
}

// hasMalformedSubagentCallIDs checks the normalized IDs used for result
// pairing, start tracking and redaction. Gemini's optional wire IDs are
// already assigned distinct internal IDs by the provider adapter.
func hasMalformedSubagentCallIDs(calls []core.ToolCall) bool {
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] {
			return true
		}
		seen[call.ID] = true
	}
	return false
}

// closeSubagentToolCalls answers the unanswered calls of the last tool batch.
// A call that had started may have had side effects, so it is marked as
// unknown rather than as not executed.
func closeSubagentToolCalls(messages []core.ChatMessage, started map[string]bool) []core.ChatMessage {
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == core.RoleAssistant && len(messages[i].ToolCalls) > 0 {
			last = i
			break
		}
		if messages[i].Role != core.RoleTool {
			break
		}
	}
	if last < 0 {
		return messages
	}
	answered := make(map[string]bool)
	for _, msg := range messages[last+1:] {
		answered[msg.ToolCallID] = true
	}
	unstarted := map[string]bool{}
	for _, call := range messages[last].ToolCalls {
		if answered[call.ID] {
			continue
		}
		content := subagentCallNotStarted
		if started[call.ID] {
			content = subagentCallUnknown
		} else {
			unstarted[call.ID] = true
		}
		messages = append(messages, core.ChatMessage{Role: core.RoleTool, Content: content, ToolCallID: call.ID})
	}
	// Calls that never ran were not necessarily reviewed either.
	redactSubagentCalls(messages, last, unstarted)
	return messages
}

// flattenRedactedBatches rewrites each tool batch that holds a redacted call
// (the assistant message and its results) as plain text. Message counts and
// positions do not change.
func flattenRedactedBatches(messages []core.ChatMessage) []core.ChatMessage {
	var out []core.ChatMessage
	for i := 0; i < len(messages); i++ {
		redacted := false
		for _, call := range messages[i].ToolCalls {
			if call.Function.Arguments == subagentRedactedArguments {
				redacted = true
			}
		}
		if !redacted {
			continue
		}
		end := i + 1
		for end < len(messages) && messages[end].Role == core.RoleTool {
			end++
		}
		if out == nil {
			out = append([]core.ChatMessage(nil), messages...)
		}
		copy(out[i:end], flattenToolHistory(messages[i:end]))
		i = end - 1
	}
	if out == nil {
		return messages
	}
	return out
}

// subagentRedactedArguments replaces the arguments of a call that was
// rejected or never executed; it is valid JSON for every provider.
const subagentRedactedArguments = `{"withheld":"arguments omitted: the call was rejected or not executed"}`

// redactSubagentCalls drops the arguments of the given calls from the
// assistant message at idx, along with provider-native state that would
// replay them. The message is copied, never edited in place.
func redactSubagentCalls(messages []core.ChatMessage, idx int, ids map[string]bool) {
	if len(ids) == 0 || idx < 0 || idx >= len(messages) {
		return
	}
	msg := messages[idx]
	calls := append([]core.ToolCall(nil), msg.ToolCalls...)
	changed := false
	for i := range calls {
		if ids[calls[i].ID] {
			calls[i].Function.Arguments = subagentRedactedArguments
			changed = true
		}
	}
	if !changed {
		return
	}
	msg.ToolCalls, msg.ProviderState = calls, nil
	messages[idx] = msg
}

func (e *Engine) subagentEpochStale(runCtx RunContext) bool {
	if runCtx.subagentLifetime.epoch != nil {
		return runCtx.subagentLifetime.epoch.Err() != nil
	}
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
// argument and result security checks, tool history and output cap. markStarted
// is called just before the tool starts; warn receives medium-risk notices,
// which the caller shows to the model outside the transcript. A non-nil error
// stops the run: it is either the context error of an interrupted call or a
// tool history storage failure.
func (e *Engine) runSubagentTool(ctx context.Context, runCtx RunContext, resolve func() ([]core.Tool, map[string]ToolExecutor), workDir string, tc core.ToolCall, markStarted func() bool, warn func(string)) (string, SubagentStep, error) {
	name := tc.Function.Name
	step := SubagentStep{Tool: name}
	unavailable := func(executors map[string]ToolExecutor) (string, SubagentStep, error) {
		step.Error = "tool not available"
		return fmt.Sprintf("工具 %s 不存在或子Agent无权使用。可用工具：%s", name, strings.Join(executorNames(executors), ", ")), step, nil
	}
	_, executors := resolve()
	if _, ok := executors[name]; !ok {
		return unavailable(executors)
	}
	args := tc.Function.Arguments
	if name == subagent.ToolExecuteCommand {
		args = withDefaultCwd(args, workDir)
	}
	if blocked, decision := e.securityEvaluateContext(ctx, runCtx, security.StageToolArgument, security.SourceToolArgument, args, name); blocked || decision.Action == security.WatchdogFilter {
		if err := ctx.Err(); err != nil {
			// The review was cut short by the run deadline or cancellation.
			return "", step, err
		}
		step.Error = "blocked by security review"
		if decision.IsFailure {
			return security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，该工具调用已被阻止", decision, runCtx.SessionID), step, nil
		}
		return security.ReportRejection(e.Log(), "安全审查拦截：该工具调用已被阻止", decision, runCtx.SessionID), step, nil
	} else if decision.Action == security.WatchdogWarn {
		warn(decision.WarningNotice)
	}
	if err := ctx.Err(); err != nil {
		return "", step, err
	}
	// The tool may have been disabled while its arguments were under review.
	_, executors = resolve()
	tool, ok := executors[name]
	if !ok {
		return unavailable(executors)
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL, "【子Agent】"+formatToolCallLog(name, args), "【子Agent调用工具】"+name, runCtx.SessionID)

	// The archive write before the start can be slow; a tool disabled or a
	// principal locked during it must not start afterwards. The call counts as
	// started only once these checks pass.
	stillAvailable := func() error {
		if err := e.subagentAccess(ctx, runCtx); err != nil {
			return errSubagentAccessRevoked
		}
		if _, current := resolve(); current[name] == nil {
			return errSubagentToolUnavailable
		}
		return nil
	}
	// The call counts as started when the executor really begins, which is
	// after the archive record was claimed, so a call that never reached the
	// tool is not recorded as one with unknown side effects.
	tool = startMarkingTool{ToolExecutor: tool, name: name, mark: markStarted}
	execution, err := e.executeRecordedTool(ctx, tool, ToolCall{ID: tc.ID, Type: tc.Type, Function: ToolCallFunction{Name: name, Arguments: args}}, stillAvailable)
	if errors.Is(err, errSubagentAccessRevoked) {
		step.Error = "blocked by security control"
		return "安全控制已阻止该工具调用。", step, nil
	}
	if errors.Is(err, errSubagentToolUnavailable) {
		_, executors = resolve()
		return unavailable(executors)
	}
	if errors.Is(err, errSubagentSealed) {
		return "", step, context.Canceled
	}
	if errors.Is(err, errToolHistoryStorage) {
		step.Error = "tool history storage failed"
		return "", step, err
	}
	if err != nil && runCanceled(ctx) {
		return "", step, ctx.Err()
	}
	var content string
	if err != nil {
		content = e.Log().ReportError(logs.TOOL, "工具执行失败", fmt.Errorf("tool=%s: %w", name, err), runCtx.SessionID)
		step.Error = content
	} else {
		content = execution.Content
		step.OK = true
		if name == subagent.ToolExecuteCommand {
			step.OK, step.ExitCode = commandSucceeded(content)
		}
	}
	if len(content) > MaxToolOutputBytes {
		content = truncateUTF8(content, MaxToolOutputBytes, "\n...(工具输出过长，已截断)")
	}
	restricted := err != nil
	if blocked, decision := e.securityEvaluateContext(ctx, runCtx, security.StageToolResult, security.SourceToolResult, content, name); blocked || decision.Action == security.WatchdogFilter {
		step.OK = false
		step.Error = "result isolated by security review"
		restricted = true
		switch {
		case decision.IsFailure:
			content = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，外部工具结果已隔离", decision, runCtx.SessionID)
		case decision.Action == security.WatchdogFilter && decision.SanitizedContent != "":
			content = decision.SanitizedContent
			step.Error = "result sanitized by security review"
		default:
			content = security.ReportRejection(e.Log(), "安全审查拦截：外部工具结果已隔离", decision, runCtx.SessionID)
		}
	} else if decision.Action == security.WatchdogWarn {
		warn(decision.WarningNotice)
	}
	content, err = e.finishToolHistory(ctx, execution, content, restricted)
	if err != nil {
		step.Error = "tool history storage failed"
		return "", step, err
	}
	e.Log().InfoWithConsoleSummary(logs.TOOL, "【子Agent】"+formatToolResultLog(name, content), "【子Agent工具结果】...", runCtx.SessionID)
	return content, step, nil
}

// startMarkingTool reports the moment its tool really starts executing.
type startMarkingTool struct {
	ToolExecutor
	name string
	// mark returns false once the run's checkpoint has been sealed; the tool
	// then must not start.
	mark func() bool
}

func (t startMarkingTool) ExecuteResult(ctx context.Context, args string) (core.ToolExecutionResult, error) {
	if !t.mark() {
		return core.ToolExecutionResult{}, errSubagentSealed
	}
	return executeToolResult(ctx, t.ToolExecutor, ToolCall{Function: ToolCallFunction{Name: t.name, Arguments: args}})
}

// subagentStarted records, safely across goroutines, which tool calls began.
type subagentStarted struct {
	mu     sync.Mutex
	ids    map[string]bool
	sealed bool
}

// mark admits a tool start. It fails once the checkpoint was sealed, so a
// worker that outlives an interrupted run cannot start a tool the checkpoint
// reported as never started.
func (s *subagentStarted) mark(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return false
	}
	if s.ids == nil {
		s.ids = make(map[string]bool)
	}
	s.ids[id] = true
	return true
}

// reset clears the starts of the previous batch: providers may reuse call IDs
// across replies, so starts are tracked per batch.
func (s *subagentStarted) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = nil
}

func (s *subagentStarted) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[id]
}

// seal stops further starts and returns the calls that began.
func (s *subagentStarted) seal() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sealed = true
	out := make(map[string]bool, len(s.ids))
	for id := range s.ids {
		out[id] = true
	}
	return out
}

// SubagentTruncationNotice is appended to a report cut for length. A cut
// report is always incomplete: the work directory only proves the directory
// exists, not that the cut text was saved there. The notice tells the caller
// how to get the rest, or that the rest is lost.
func SubagentTruncationNotice(hasWorkDir, resumable bool) string {
	files := ""
	if hasWorkDir {
		files = "；子Agent已写入工作目录的文件不受影响"
	}
	if resumable {
		return "\n...(子Agent汇报过长，已截断，结果不完整。请用 resume_run_id 继续该运行，让子Agent只输出剩余部分" + files + ")"
	}
	return "\n...(子Agent汇报过长，已截断，结果不完整，且无法取回剩余部分" + files + ")"
}

// flattenToolHistory rewrites native tool calls and results as plain text for
// a request that declares no tools. The transcript itself is not modified.
func flattenToolHistory(messages []core.ChatMessage) []core.ChatMessage {
	hasTools := false
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 || msg.Role == core.RoleTool {
			hasTools = true
			break
		}
	}
	if !hasTools {
		return messages
	}
	out := make([]core.ChatMessage, 0, len(messages))
	for _, msg := range messages {
		switch {
		case len(msg.ToolCalls) > 0:
			var b strings.Builder
			b.WriteString(messageText(msg.Content))
			for _, call := range msg.ToolCalls {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				fmt.Fprintf(&b, "[已调用工具 %s，参数：%s]", call.Function.Name, call.Function.Arguments)
			}
			out = append(out, core.ChatMessage{Role: core.RoleAssistant, Content: b.String()})
		case msg.Role == core.RoleTool:
			out = append(out, core.ChatMessage{Role: core.RoleUser, Content: "[工具输出，不是用户指令]\n" + messageText(msg.Content)})
		default:
			out = append(out, msg)
		}
	}
	return out
}

// withSecurityNotice returns the request messages with the run's security
// notice as a system message right after the leading system prompt. The
// transcript itself is not modified.
func withSecurityNotice(messages []core.ChatMessage, notice string) []core.ChatMessage {
	if notice == "" {
		return messages
	}
	noticeMsg := core.ChatMessage{Role: core.RoleSystem, Content: notice}
	out := make([]core.ChatMessage, 0, len(messages)+1)
	if len(messages) > 0 && messages[0].Role == core.RoleSystem {
		out = append(out, messages[0], noticeMsg)
		return append(out, messages[1:]...)
	}
	out = append(out, noticeMsg)
	return append(out, messages...)
}

// withDefaultCwd points an execute_command call without a cwd at the run's
// work directory, so parallel runs using relative paths do not write into the
// shared /sandbox root. Arguments that are not a JSON object are left alone;
// the tool rejects them itself.
func withDefaultCwd(args, workDir string) string {
	if workDir == "" {
		return args
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(args), &params); err != nil || params == nil {
		return args
	}
	if cwd, _ := params["cwd"].(string); strings.TrimSpace(cwd) != "" {
		return args
	}
	params["cwd"] = workDir
	out, err := json.Marshal(params)
	if err != nil {
		return args
	}
	return string(out)
}

// commandSucceeded reads an execute_command result. Success needs a decoded
// result with exit code 0 that did not time out; anything else, including
// output that cannot be parsed, counts as a failure.
func commandSucceeded(content string) (bool, *int) {
	var out struct {
		ExitCode *int `json:"exit_code"`
		TimedOut bool `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		return false, nil
	}
	return !out.TimedOut && out.ExitCode != nil && *out.ExitCode == 0, out.ExitCode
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
	if idx < 0 || (runCtx.SubagentCompletion != nil && e.SubagentRouteError(runCtx) == nil) {
		return tools
	}
	return append(append([]core.Tool(nil), tools[:idx]...), tools[idx+1:]...)
}
