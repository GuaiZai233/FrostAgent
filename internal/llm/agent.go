package llm

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/poke"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storageusage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
	"github.com/google/uuid"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ToolExecutor interface {
	Name() string
	Description() string
	Parameters() map[string]any
	Execute(args string) (string, error)
}

const (
	StaySilentToolName    = agent.StaySilentToolName
	AssistantSilentMarker = agent.AssistantSilentMarker

	// DefaultMaxIterations is the fallback loop iteration limit for LLM execution.
	DefaultMaxIterations = agentservice.DefaultMaxIterations

	MaxSingleInputTokens    = 32000
	MaxContextTokens        = 128000    // Subagent transcript budget only; dialogue relies on the provider.
	MaxToolOutputBytes      = 128 << 10 // Per model-facing tool body, before the truncation notice and reference.
	maxDeliveryPayloadBytes = 64 << 10
)

// ErrMaxIterationsReached indicates the agent exhausted its allowed iterations without a final response.
var ErrMaxIterationsReached = agentservice.ErrMaxIterationsReached

// IsStaySilentTool reports whether the tool name matches stay_silent.
func IsStaySilentTool(name string) bool {
	return name == StaySilentToolName
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// AgentRunResult carries the final content and side-effect decisions from one
// agent loop. Silent is true when the model successfully invokes the terminal
// stay_silent tool or returns the standalone internal silence marker. Provider
// failures never set it. Banned is true when the turn was terminated by an
// autonomous ban action (ban_user tool). OutputBlocked is true when the final
// answer was blocked or failed-closed by the security watchdog.
type AgentRunResult struct {
	deliveryRef      observation.DeliveryRef // Host-only correlation, never serialized or supplied by the model.
	Content          string
	finalMessage     *core.ChatMessage // Only the reply log can reuse this for identical confirmed text.
	MemoryWritten    bool
	Silent           bool
	StaySilentCalled bool
	SilenceReason    string // "stay_silent", "security_block", "route_disabled", "canceled", "epoch_changed", "provider_fallback"
	Banned           bool
	OutputBlocked    bool
	Usage            core.Usage
	Error            error         `json:"-"`
	LLMFailed        bool          // Dialogue route or model response failed; excludes security, billing, and tool errors.
	Transcript       []ChatMessage `json:"-"` // Request-private checkpoint; never committed as public history.
}

// IsProactiveAllowedTool reports whether a tool is safe to invoke during an unaddressed proactive turn.
// Proactive turns allow terminal silence and memory. Sticker delivery and
// other external or privileged tools remain disallowed.
func IsProactiveAllowedTool(name string) bool {
	switch name {
	case StaySilentToolName:
		return true
	case "memory":
		return true
	default:
		return false
	}
}

// Engine 结构体，用于管理智能体的执行
type Engine struct {
	agentRun    *pluginlife.Run // Set only on the engine owned by this plugin generation.
	ToolHistory *toolhistory.Store
	ChatHistory *chathistory.Recorder
	TokenUsage  *tokenusage.Store
	// StorageUsage estimates this instance's persistent storage footprint.
	StorageUsage *storageusage.Collector
	PokeGate     poke.Gate
	// BannedRejectGate rate-limits security rejection replies sent to banned users.
	BannedRejectGate poke.Gate
	*runtimescope.Scope
	MaxIterations int
	// ToolRegistry and SubagentTools remain the management/legacy facade.
	// Once installed, model dispatch never resolves an executor from these maps.
	ToolRegistry           map[string]ToolExecutor
	toolRegistry           *toolruntime.Registry
	observations           observation.Publisher
	mcpDirectory           *mcp.Directory
	Provider               core.LLMProvider // LLM 供应商接口
	BaseURL                string           // API 地址
	APIKey                 string           // API 密钥
	ModelName              string           // 模型名称
	Models                 *modelservice.Client
	VisionProvider         core.LLMProvider
	MediaProvider          core.LLMProvider // Audio/video transcription workload.
	SessionManager         *SessionManager  // 会话上下文管理器
	Dispatcher             core.MessageDispatcher
	Awareness              *AwarenessService
	StartedAt              time.Time // 引擎启动时间
	Version                string    // 版本号
	TotalMessagesProcessed atomic.Int64

	// Billing integration (optional, nil = billing disabled)
	BillingClient *billing.Client
	BillingConfig billing.Config

	MemoryPolicy MemoryPolicy
	// Legacy component fields for direct constructors and host services.
	MemoryEmbeddings  *memory.Embeddings
	MemoryReader      *memory.Reader
	MemoryWriter      *memory.Writer
	MemoryGateway     *memory.Gateway
	MemoryCatalog     *memory.CatalogStore
	MemoryReflections *memory.ReflectionManager
	GroupManager      *memory.GroupManager
	GroupCompactor    *GroupCompactor
	GroupSummaryStore *groupsummary.Store

	// DialoguePrompt carries formatted few-shot persona examples (optional)
	DialoguePrompt string
	dialogueMu     sync.RWMutex

	// MCP Manager (optional, nil = MCP disabled)
	MCPManager  *mcp.Manager
	SkillPolicy SkillPolicy
	Skills      *skills.Store // Legacy direct constructors only.

	// Sandbox integration (optional, nil = sandbox disabled)
	SandboxBackend  sandbox.Backend
	sandboxSessions sandboxSessions

	// Subagent integration (optional, nil provider = use_subagent unavailable).
	// SubagentTools holds tools only subagents may call; they never reach the
	// main model's tool list.
	SubagentProvider      core.LLMProvider
	SubagentTools         map[string]ToolExecutor
	SubagentMaxIterations int
	SubagentRunTimeout    time.Duration
	subagentRuns          subagentRunStore
	subagentJobs          subagentScheduler

	// Security is shared by every runtime owned by the Control Plane.
	Security   *security.Controller
	InstanceID string
	policy     dialoguePolicySlot
}

// DropRejectedGroupMessage keeps a failed SQL purge from being ignored by the
// adapter. Canceling the runtime scope stops new work until it is rebuilt.
func (e *Engine) DropRejectedGroupMessage(session *SessionContext, guard *StagedGroupCompactGuard, messageID, senderID string) {
	if session == nil {
		return
	}
	var err error
	if guard != nil {
		_, err = guard.DropChecked()
	} else {
		_, err = session.DropGroupCompactMessageChecked(messageID, senderID)
	}
	e.PauseOnStorageError(err)
}

func (e *Engine) PauseOnStorageError(err error) {
	if err == nil {
		return
	}
	e.Log().Error(logs.SYSTEM, fmt.Sprintf("数据库状态更新失败，实例已暂停: %v", err))
	if e.Scope != nil {
		e.Scope.Cancel()
	}
}

func (e *Engine) durableSessionsEnabled() bool {
	return e != nil && e.SessionManager != nil && e.SessionManager.Checkpoints != nil
}

func (e *Engine) handleMemoryStorageError(err error) {
	e.ContinueAfterMemoryStorageError(err)
}

// ContinueAfterMemoryStorageError covers optional observation/extraction only.
// Security purges and access checks retain their existing fail-closed behavior.
func (e *Engine) ContinueAfterMemoryStorageError(err error) bool {
	if e.durableSessionsEnabled() {
		e.Log().Warn(logs.SYSTEM, "记忆数据库暂不可用，本次记忆写入失败，聊天继续")
		return true
	}
	e.PauseOnStorageError(err)
	return false
}

func (e *Engine) memoryFailure(operation string, err error) AgentRunResult {
	wrapped := fmt.Errorf("%s: %w", operation, err)
	if e.Scope != nil && e.Scope.Config != nil && e.Scope.Config.IsDatabase() {
		e.PauseOnStorageError(wrapped)
	}
	return AgentRunResult{Error: wrapped}
}

// EffectiveMaxIterations resolves the effective iteration limit captured
// on Engine.MaxIterations, falling back to DefaultMaxIterations (35) if unset.
// It preserves restart-required semantics so running engines do not mutate
// mid-flight before an instance restart.
func (e *Engine) EffectiveMaxIterations() int {
	if e != nil && e.MaxIterations > 0 {
		return e.MaxIterations
	}
	return DefaultMaxIterations
}

// Run 执行智能体的主循环（单次无状态调用）
func (e *Engine) Run(prompt string) string {
	systemPrompt := e.Getenv("SYSTEM_PROMPT")
	if e.PersonaDialogue() != "" {
		if systemPrompt != "" {
			systemPrompt += "\n\n" + e.PersonaDialogue()
		} else {
			systemPrompt = e.PersonaDialogue()
		}
	}
	messages := []ChatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: prompt},
	}
	result := e.runLoop(e.newRoutingContext(), messages)
	return result
}

// RunMessages 执行智能体的主循环（直接传入消息数组）
func (e *Engine) RunMessages(messages []ChatMessage) string {
	// 如果消息数组中没有 system 提示词，添加一个
	if len(messages) == 0 || messages[0].Role != "system" {
		systemPrompt := e.Getenv("SYSTEM_PROMPT")
		if e.PersonaDialogue() != "" {
			if systemPrompt != "" {
				systemPrompt += "\n\n" + e.PersonaDialogue()
			} else {
				systemPrompt = e.PersonaDialogue()
			}
		}
		messages = append([]ChatMessage{
			{Role: "system", Content: systemPrompt},
		}, messages...)
	}
	return e.runLoop(e.newRoutingContext(), messages)
}

func (e *Engine) newRoutingContext() context.Context {
	ctx := runtimescope.WithContext(e.Context(), e.Scope)
	if e.Models == nil {
		return ctx
	}
	var run RunContext
	ctx = e.pinModelSnapshot(ctx, &run)
	return withRunContext(ctx, run)
}

// pinModelSnapshot keeps route metadata and every model call on the same view.
func (e *Engine) pinModelSnapshot(ctx context.Context, run *RunContext) context.Context {
	if e.Models == nil {
		return ctx
	}
	if run.RouteSnapshot == nil {
		run.RouteSnapshot = e.Models.SnapshotForTurn(ctx)
	}
	return e.Models.WithSnapshot(ctx, run.RouteSnapshot)
}

// RunMessagesWithUser 执行智能体的主循环（带记忆上下文）。
// owner 是私聊 userID 或 group:<群号>；传空则跳过记忆。
func (e *Engine) RunMessagesWithUser(
	messages []ChatMessage,
	owner string,
	ownerType memory.OwnerType,
) AgentRunResult {
	return e.RunMessagesWithContext(messages, RunContext{
		Owner:     owner,
		OwnerType: ownerType,
	})
}

// buildContextSystemPrompt combines stable instructions. Adapters put the
// current time in their per-turn response guidance.
func buildContextSystemPrompt(systemPrompt, dialoguePrompt string) string {
	var parts []string
	if systemPrompt != "" {
		parts = append(parts, systemPrompt)
	}
	if dialoguePrompt != "" {
		parts = append(parts, dialoguePrompt)
	}
	return strings.Join(parts, "\n\n")
}

// RunMessagesWithContext runs one agent request with owner and transport hooks
// scoped to that request instead of mutable Engine fields.
func (e *Engine) RunMessagesWithContext(
	messages []ChatMessage,
	runContext RunContext,
) AgentRunResult {
	return e.runMessagesWithContext(messages, runContext, nil)
}

// Keep the optional reply consumer outside RunContext: neither providers nor
// tools receive it. Finish while session and generation admission are still held.
func (e *Engine) runMessagesWithContext(messages []ChatMessage, runContext RunContext, finish func(context.Context, *AgentRunResult)) AgentRunResult {
	ctx, leave, ok := e.enterAgent(e.Context())
	if !ok {
		return AgentRunResult{Silent: true, SilenceReason: "agent_retired", Error: pluginlife.ErrRetired}
	}
	defer leave()
	if !runContext.Mock && runContext.SessionID != "" && e.SessionManager != nil {
		if session, ok := e.SessionManager.Get(runContext.SessionID); ok {
			if err := session.(*SessionContext).RecoveryError(); err != nil {
				return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "会话快照暂时无法恢复，请检查存储状态", err, runContext.SessionID), Error: err}
			}
		}
	}
	if runContext.ToolHistoryRunID == "" {
		runContext.ToolHistoryRunID = uuid.NewString()
	}
	if runContext.Turn != nil {
		runContext.SkillState = runContext.Turn.SkillSession()
	}
	if !runContext.Mock {
		e.RecordBotTurn()
	}
	if runContext.Context != nil {
		ctx = pluginlife.CarryCallPathMarkers(ctx, runContext.Context)
		var cancel context.CancelFunc
		if deadline, ok := runContext.Context.Deadline(); ok {
			ctx, cancel = context.WithDeadline(ctx, deadline)
		} else {
			ctx, cancel = context.WithCancel(ctx)
		}
		defer cancel()
		stop := context.AfterFunc(runContext.Context, cancel)
		defer stop()
		if runContext.Context.Err() != nil {
			cancel()
		}
	}
	if runContext.Turn != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(runContext.Turn.Context(), cancel)
		defer stop()
		if runContext.Turn.Interrupted() {
			cancel()
		}
	}
	accessErr := e.securityAccessContext(ctx, runContext)
	if ctx.Err() != nil || runContext.Turn.Interrupted() {
		if accessErr == nil || errors.Is(accessErr, context.Canceled) {
			e.retainInterruptedSkillInput(runContext, messages)
		}
		return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
	}
	if accessErr != nil {
		return AgentRunResult{Silent: true, SilenceReason: "security_block", Error: accessErr}
	}
	owner := runContext.Owner
	tempChat := runContext.TempChat
	policy, turn := e.memoryPolicy(), runContext.MemoryTurn()
	policy.RememberRoute(turn)
	ctx = e.pinModelSnapshot(ctx, &runContext)
	if ctx.Err() != nil || runContext.Turn.Interrupted() {
		e.retainInterruptedSkillInput(runContext, messages)
		return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
	}
	ctx = withRunContext(ctx, runContext)
	if runContext.Proactive && runContext.ProactiveStickerOnly {
		return e.staySilentForInboundSticker(ctx, messages, runContext)
	}
	if runContext.Awareness || len(messages) == 0 || messages[0].Role != "system" {
		systemPrompt := buildContextSystemPrompt(e.Getenv("SYSTEM_PROMPT"), e.PersonaDialogue())
		if tempChat != nil && tempChat.NoPersonality {
			systemPrompt = ""
		}
		fragment, memoryErr := policy.Recall(ctx, turn, extractLastUserMessage(messages))
		if memoryErr != nil {
			if !e.durableSessionsEnabled() {
				return e.memoryFailure("assemble memory context", memoryErr)
			}
			e.Log().Warn(logs.SYSTEM, "记忆数据库暂不可用，本轮使用会话上下文继续聊天；依赖数据库的记忆操作暂不可用")
		} else {
			systemPrompt += fragment
		}

		messages = append([]ChatMessage{
			{Role: "system", Content: systemPrompt},
		}, messages...)
	}

	// Persist the assembled system prompt so Session Context Inspector can show
	// the real dynamically-built prompt (instructions + dialogue + memory) rather than a
	// static reconstruction. SessionID is intentionally separate from the memory
	// owner namespace (for example private:123 versus owner 123).
	sessionID := strings.TrimSpace(runContext.SessionID)
	if sessionID == "" {
		// Backward compatibility for direct callers whose owner is also the
		// session key. Adapters should always provide SessionID explicitly.
		sessionID = owner
	}
	if sessionID != "" && e.SessionManager != nil {
		if sessCore, ok := e.SessionManager.Get(sessionID); ok {
			if sess, isSess := sessCore.(*SessionContext); isSess {
				if runContext.Mock {
					sess.MarkMock()
				}
				// Mock (Direct Chat) runs never publish their prompt to the
				// session-level Prompt Inspector.
				if sysContent, ok := messages[0].Content.(string); ok && !runContext.Mock && tempChat == nil {
					modelName := e.ModelName
					if e.Models != nil {
						if _, target, err := e.Models.ResolveForTurn(ctx, modelservice.WorkloadDialogue, runContext.RouteScope); err == nil {
							modelName = target.UpstreamModel
						}
					}
					sess.SetLastPromptTrace(sysContent, modelName)
				}
				var cancelRun func()
				var currentEpoch uint64
				if runContext.Turn == nil {
					ctx, currentEpoch, cancelRun = sess.BeginRun(ctx)
					defer cancelRun()
				} else {
					currentEpoch = sess.Epoch()
				}
				if runContext.Epoch == 0 {
					runContext.Epoch = currentEpoch
				}
				ctx = withRunContext(ctx, runContext)
			}
		}
	}

	result := e.runLoopWithResult(ctx, messages)
	if finish != nil {
		finish(ctx, &result)
	}
	return result
}

// EnqueueExtractionTurn buffers one completed turn. Extraction runs only when
// the session-specific random threshold is reached.
func (e *Engine) EnqueueExtractionTurn(
	session *SessionContext,
	items []memory.PendingExtractionItem,
) {
	e.EnqueueExtractionTurnAtEpoch(session, 0, items)
}

// EnqueueExtractionTurnAtEpoch admits the turn only while the session is still
// at epoch. Admission runs under the reset lock, so a turn that finished across
// a /reset cannot enter the new session's extraction batch. Epoch 0 disables
// the check.
func (e *Engine) EnqueueExtractionTurnAtEpoch(
	session *SessionContext,
	epoch uint64,
	items []memory.PendingExtractionItem,
) {
	if e == nil || session == nil || len(items) == 0 {
		return
	}
	minTurns, maxTurns := e.memoryPolicy().BatchLimits()
	if minTurns == 0 {
		return
	}
	var (
		batch PendingExtractionBatch
		ready bool
	)
	admit := func() {
		batch, ready = session.EnqueuePendingTurn(items, minTurns, maxTurns)
	}
	// Epoch 0 keeps the legacy unguarded path. It must not take the reset lock:
	// callers such as commitAssistantHistory already hold it.
	if epoch == 0 {
		admit()
	} else if !session.WithEpochCommit(epoch, admit) {
		return
	}
	if !ready {
		return
	}
	e.Go(func() { e.extractPendingBatch(batch) })
}

func (e *Engine) extractPendingBatch(batch PendingExtractionBatch) {
	if batch.Session == nil || len(batch.Items) == 0 {
		return
	}
	ctx, _, cleanup := batch.Session.BeginExtraction(e.Context())
	defer cleanup()

	validator := func() bool {
		return ctx.Err() == nil && batch.Session.Epoch() == batch.Epoch
	}

	if !validator() {
		return
	}

	if err := e.memoryPolicy().ExtractBatch(ctx, batch.Items, validator); err != nil {
		e.handleMemoryStorageError(err)
	}
}

// extractLastUserMessage 从消息数组中提取最后一条用户消息的内容。
func extractLastUserMessage(messages []ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			switch content := messages[i].Content.(type) {
			case string:
				return content
			case []core.ContentPart:
				var texts []string
				for _, part := range content {
					if part.Type == string(core.ContentPartTypeText) && part.Text != "" {
						texts = append(texts, part.Text)
					}
				}
				return strings.Join(texts, "\n")
			}
			return ""
		}
	}
	return ""
}

// Deprecated: automatic extraction now uses per-session pending turns.
// buildExtractionContext remains for compatibility with existing callers and
// tests that validate the previous two-turn extraction window.
//
// buildExtractionContext returns the recent user/assistant text exchanges
// that the background extractor needs to detect implicit corrections and
// updates to previously saved memories. It anchors on the agent's final
// reply for the current turn and walks backward through the conversation,
// collecting up to two user messages and any assistant text replies
// between them so the LLM can see both the prior claim and the correction.
//
// System, tool, and tool-call assistant messages (no text content) are
// filtered out — the extractor only needs the conversation narrative.
// The window is intentionally small: it preserves the 9ad77fe guarantee
// that older session history is not re-extracted, while giving the
// extractor enough context to recognise when the user is correcting
// a previous fact.
func buildExtractionContext(messages []ChatMessage, finalReply string) []core.ChatMessage {
	if finalReply == "" {
		return nil
	}
	type pick struct {
		role core.MessageRole
		body any
	}
	var picked []pick
	// Anchor with the agent's final reply for the current turn.
	picked = append(picked, pick{core.RoleAssistant, finalReply})
	// Walk backward, collect up to 2 user messages plus the assistant text
	// replies that follow them. Assistant messages with empty or non-string
	// content (tool-call turns) are skipped.
	userCount := 0
	for i := len(messages) - 1; i >= 0 && userCount < 2; i-- {
		m := messages[i]
		switch m.Role {
		case "user":
			picked = append(picked, pick{core.RoleUser, m.Content})
			userCount++
		case "assistant":
			if s, ok := m.Content.(string); ok && s != "" {
				picked = append(picked, pick{core.RoleAssistant, s})
			}
		}
	}
	// Reverse to chronological order.
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	out := make([]core.ChatMessage, len(picked))
	for i, p := range picked {
		out[i] = core.ChatMessage{Role: p.role, Content: p.body}
	}
	return out
}

// RunWithSession 执行智能体的主循环（带会话上下文）
func (e *Engine) RunWithSession(sessionID string, prompt string) string {
	session := e.SessionManager.GetOrCreate(sessionID)
	if err := session.RecoveryError(); err != nil {
		return e.Log().ReportError(logs.SYSTEM, "会话快照暂时无法恢复，请检查存储状态", err, sessionID)
	}

	// 加锁保护会话内部状态
	session.Lock()
	defer session.Unlock()

	// get history msg
	messages := session.History

	// if new session, add system prompt
	if len(messages) == 0 {
		systemPrompt := e.Getenv("SYSTEM_PROMPT")
		messages = append(messages, ChatMessage{Role: "system", Content: systemPrompt})
	}

	// add user input
	messages = append(messages, ChatMessage{Role: "user", Content: prompt})

	result := e.runLoop(e.Context(), messages)

	// 修改后的 messages 写回
	session.History = e.trimMessagesForSession(messages)
	session.UpdatedAt = time.Now()

	return result
}

// runLoop 核心循环逻辑
func (e *Engine) runLoop(ctx context.Context, messages []ChatMessage) string {
	return e.runLoopWithResult(ctx, messages).Content
}

// isStandaloneAssistantSilentMarker prevents the internal history marker from
// leaking to adapters when a model imitates a previous silent assistant turn.
// Embedded references remain ordinary user-visible content.
func isStandaloneAssistantSilentMarker(content string) bool {
	return strings.TrimSpace(content) == AssistantSilentMarker
}

// effectiveMaxHistory 返回当前生效的历史消息上限：
// 优先读 MAX_CONTEXT_MESSAGES env（运行期修改即时生效），否则回退到 fallback。
func effectiveMaxHistory(fallback int, scopes ...*runtimescope.Scope) int {
	scope := runtimescope.First(scopes)
	if v := scope.Getenv("MAX_CONTEXT_MESSAGES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= minHistory {
			return n
		}
	}
	return fallback
}

// TrimSession 将会话持久化的历史裁剪到配置的消息上限
// （MAX_CONTEXT_MESSAGES env，未配置时回退 SessionManager.MaxHistory）。
func (e *Engine) TrimSession(session *SessionContext, routes ...modelservice.Scope) {
	if session == nil {
		return
	}
	limit := effectiveMaxHistory(e.SessionManager.MaxHistory, e.Scope)
	if e.GroupCompactor != nil && isPrivateConversation(session.ConversationID) && !session.IsMock() {
		route := modelservice.Scope{Platform: "onebot"}
		if len(routes) > 0 {
			route = routes[0]
		}
		threshold := max(1, min(e.GroupCompactor.BufferSize(), limit-2))
		e.triggerPrivateCompact(session, route, threshold)
		// Keep the configured dialogue budget even when compaction is slow,
		// unavailable or disabled. A captured snapshot owns its own copy.
		session.trimPrivateHistory(limit)
		return
	}
	session.TrimHistory(limit)
}

// trimMessagesForSession 改进的裁剪逻辑，确保工具链完整
func (e *Engine) trimMessagesForSession(messages []ChatMessage) []ChatMessage {
	maxHistory := effectiveMaxHistory(e.SessionManager.MaxHistory, e.Scope)
	if len(messages) <= maxHistory+1 {
		return messages
	}

	// 始终保留第一条 system prompt
	startIdx := len(messages) - maxHistory

	// 如果起始位置是一条 tool 消息，必须向前追溯到对应的 assistant 消息
	// 否则 API 会报错：tool message must follow assistant message with tool_calls
	for startIdx > 1 && messages[startIdx].Role == "tool" {
		startIdx--
	}

	trimmed := make([]ChatMessage, 0, len(messages)-startIdx+1)
	trimmed = append(trimmed, messages[0])
	trimmed = append(trimmed, messages[startIdx:]...)
	return trimmed
}

type turnToolCatalogKey struct{}

// TurnHasTool reports whether this request advertised the named tool.
func TurnHasTool(ctx context.Context, name string) bool {
	catalog, _ := ctx.Value(turnToolCatalogKey{}).(*toolruntime.Snapshot)
	return catalog.Has(name)
}

// EffectiveTools returns enabled definitions outside a particular Run.
func (e *Engine) EffectiveTools() []core.Tool {
	if e == nil {
		return nil
	}
	_, snapshot := e.requestRegistry().Snapshot(context.Background(), nil)
	tools := snapshot.Tools()
	e.applyToolGuidance(tools, nil)
	return tools
}

// ModelTools returns the current effective tools sorted by name.
func (e *Engine) ModelTools() []core.Tool {
	return e.EffectiveTools()
}

// ConvertToCoreMessages converts internal ChatMessage to core.ChatMessage
func ConvertToCoreMessages(msgs []ChatMessage) []core.ChatMessage {
	return convertToCoreMessages(msgs)
}

// GroupRawLimit returns the maximum number of recent uncompacted group messages
// to include in the context. This strictly matches the current GroupCompactor's buffer size.
func (e *Engine) GroupRawLimit() int {
	if e != nil && e.GroupCompactor != nil {
		if size := e.GroupCompactor.BufferSize(); size > 0 {
			return size
		}
	}
	return DefaultGroupCompactBufferSize
}

// GroupRawMaxChars dynamically returns the total character budget for uncompacted
// group messages from the current runtime environment.
func (e *Engine) GroupRawMaxChars() int {
	if e == nil {
		return LoadGroupRawContextConfigFromEnv().MaxChars
	}
	cfg := LoadGroupRawContextConfigFromEnv(e.Scope)
	return cfg.MaxChars
}

// convertToCoreMessages converts internal ChatMessage to core.ChatMessage
func convertToCoreMessages(msgs []ChatMessage) []core.ChatMessage {
	res := make([]core.ChatMessage, len(msgs))
	for i, m := range msgs {
		coreMsg := core.ChatMessage{
			SyntheticToolCall: m.SyntheticToolCall,
			SystemTrigger:     m.systemTrigger,
			Role:              core.MessageRole(m.Role),
			Content:           m.Content,
			ToolCallID:        m.ToolCallID,
			ProviderState:     m.ProviderState,
		}
		if len(m.ToolCalls) > 0 {
			coreMsg.ToolCalls = make([]core.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				coreMsg.ToolCalls[j] = core.ToolCall{
					ID:   tc.ID,
					Type: tc.Type,
					Function: core.ToolCallFunction{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}
			}
		}
		res[i] = coreMsg
	}
	return res
}

func (e *Engine) SetDialoguePrompt(prompt string) {
	e.dialogueMu.Lock()
	defer e.dialogueMu.Unlock()
	e.DialoguePrompt = prompt
}

func (e *Engine) PersonaDialogue() string {
	e.dialogueMu.RLock()
	defer e.dialogueMu.RUnlock()
	return e.DialoguePrompt
}

func formatToolCallLog(name string, args string) string {
	return fmt.Sprintf("【智能体调用工具】%s，参数: %s", name, args)
}

func formatToolResultLog(_ string, result string) string {
	return fmt.Sprintf("【工具执行结果】%s", result)
}

// withCurrentSecurityNotice hands use_subagent the warnings merged during this
// run. The context still carries the RunContext from the start of the run, so
// without this a subagent would not see a warning raised on earlier tool calls
// or on its own delegation arguments. Other tools keep the context unchanged.
func withCurrentSecurityNotice(ctx context.Context, tool string, current RunContext) context.Context {
	if tool != SubagentToolName {
		return ctx
	}
	carried, ok := RunContextFromContext(ctx)
	if !ok || carried.SecurityNotice == current.SecurityNotice {
		return ctx
	}
	carried.SecurityNotice = current.SecurityNotice
	// This trusted overlay changes only the notice, not request authority.
	return context.WithValue(ctx, runContextKey{}, carried)
}

func mergeSecurityNotice(runCtx *RunContext, notice string) {
	if runCtx == nil || strings.TrimSpace(notice) == "" {
		return
	}
	notice = strings.TrimSpace(notice)
	if runCtx.SecurityNotice == "" {
		runCtx.SecurityNotice = notice
		return
	}
	if !strings.Contains(runCtx.SecurityNotice, notice) {
		runCtx.SecurityNotice = runCtx.SecurityNotice + "\n\n" + notice
	}
}

// userContentText extracts the speakable text of a user message. Multimodal
// parts contribute their text and a placeholder per image; unknown shapes yield
// an empty string rather than a stale value.
func userContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []core.ContentPart:
		var lines []string
		for _, part := range v {
			switch {
			case part.Type == string(core.ContentPartTypeText) && part.Text != "":
				lines = append(lines, part.Text)
			case part.Type == string(core.ContentPartTypeImage):
				lines = append(lines, "[图片]")
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}
