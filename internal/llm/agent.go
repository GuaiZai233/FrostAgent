package llm

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/poke"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storageusage"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/google/uuid"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type ToolExecutor interface {
	Name() string
	Description() string
	Parameters() map[string]any
	Execute(args string) (string, error)
}

const (
	StaySilentToolName    = "stay_silent"
	AssistantSilentMarker = "<assistant_silent />"

	// sendRichImageToolName mirrors tools.SendRichImageToolName; internal/llm
	// must not import internal/tools (import cycle).
	sendRichImageToolName = "send_rich_image"

	// DefaultMaxIterations is the fallback loop iteration limit for LLM execution.
	DefaultMaxIterations = 35

	MaxSingleInputTokens = 32000
	MaxContextTokens     = 128000
	MaxToolOutputBytes   = 65536 // 64KB
)

// ErrMaxIterationsReached indicates the agent exhausted its allowed iterations without a final response.
var ErrMaxIterationsReached = errors.New("达到最大迭代次数，未能得出最终答案")

// IsStaySilentTool reports whether the tool name matches stay_silent.
func IsStaySilentTool(name string) bool {
	return name == StaySilentToolName
}

// IsToolErrorVisible reports whether the tool's execution errors are authored
// as model-safe, actionable diagnostics. Their error results reach the model
// verbatim instead of a masked [FrostAgent 错误] (Ref_ID) reference, and their
// tool history originals are not quarantined.
func IsToolErrorVisible(name string) bool {
	return name == sendRichImageToolName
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
	Content          string
	FinalMessage     *core.ChatMessage // Original terminal response; state is reusable only for identical confirmed text.
	MemoryWritten    bool
	Silent           bool
	StaySilentCalled bool
	SilenceReason    string // "stay_silent", "security_block", "route_disabled", "canceled", "epoch_changed", "provider_fallback"
	Banned           bool
	OutputBlocked    bool
	Usage            core.Usage
	Error            error
	LLMFailed        bool          // Dialogue route or model response failed; excludes security, billing, and tool errors.
	Transcript       []ChatMessage // Request-private checkpoint; never committed as public history.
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

func (e *Engine) isToolAllowedForProactive(name string) bool {
	// The sticker ban cannot be overridden by a tool's proactive opt-in.
	if name == "send_sticker" {
		return false
	}
	if IsProactiveAllowedTool(name) {
		return true
	}
	if tool, exists := e.findToolExecutor(name); exists {
		if pa, ok := tool.(interface{ IsProactiveAllowed() bool }); ok {
			return pa.IsProactiveAllowed()
		}
	}
	return false
}

// Engine 结构体，用于管理智能体的执行
type Engine struct {
	ToolHistory *toolhistory.Store
	ChatHistory *chathistory.Recorder
	TokenUsage  *tokenusage.Store
	// StorageUsage estimates this instance's persistent storage footprint.
	StorageUsage *storageusage.Collector
	PokeGate     poke.Gate
	// BannedRejectGate rate-limits security rejection replies sent to banned users.
	BannedRejectGate poke.Gate
	*runtimescope.Scope
	MaxIterations          int
	ToolRegistry           map[string]ToolExecutor
	Provider               core.LLMProvider // LLM 供应商接口
	BaseURL                string           // API 地址
	APIKey                 string           // API 密钥
	ModelName              string           // 模型名称
	ModelRouter            *modelrouter.Manager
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

	// Memory components (optional, nil = memory disabled)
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
	MCPManager *mcp.Manager
	Skills     *skills.Store

	// Sandbox integration (optional, nil = sandbox disabled)
	SandboxBackend sandbox.Backend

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
	Security        *security.Controller
	InstanceID      string
	stickerActivity stickerActivityState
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
	if e.ModelRouter == nil {
		return ctx
	}
	snapshot := e.ModelRouter.Snapshot()
	ctx = e.ModelRouter.WithSnapshot(ctx, snapshot)
	return withRunContext(ctx, RunContext{RouteSnapshot: snapshot})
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
	if err := e.securityAccess(runContext); err != nil {
		return AgentRunResult{Silent: true, SilenceReason: "security_block", Error: err}
	}
	owner := runContext.Owner
	tempChat := runContext.TempChat
	if owner != "" && e.MemoryWriter != nil && tempChat == nil {
		e.MemoryWriter.RememberRoute(owner, core.RouteContext{
			Platform: runContext.RouteScope.Platform,
			GroupID:  runContext.RouteScope.GroupID,
		})
	}
	ctx := e.Context()
	if runContext.Context != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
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
	if e.ModelRouter != nil {
		if runContext.RouteSnapshot == nil {
			runContext.RouteSnapshot = e.ModelRouter.Snapshot()
		}
		ctx = e.ModelRouter.WithSnapshot(ctx, runContext.RouteSnapshot)
	}
	ctx = withRunContext(ctx, runContext)
	if runContext.Proactive && runContext.ProactiveStickerOnly {
		return e.staySilentForInboundSticker(ctx, messages, runContext)
	}
	if runContext.Awareness || len(messages) == 0 || messages[0].Role != "system" {
		systemPrompt := buildContextSystemPrompt(e.Getenv("SYSTEM_PROMPT"), e.PersonaDialogue())
		// A temporary conversation reads memory without ever recording a recall,
		// and each option removes its own slice of the prompt.
		noCatalog := tempChat != nil && (tempChat.NoPersonality || tempChat.NoMemory)
		noRecall := tempChat != nil && tempChat.NoMemory
		recordRecall := !runContext.Mock && tempChat == nil
		if tempChat != nil && tempChat.NoPersonality {
			systemPrompt = ""
		}

		basePrompt := systemPrompt
		memoryErr := func() error {
			isGroupChat := runContext.RouteScope.GroupID != "" || runContext.OwnerType == memory.OwnerGroup || strings.HasPrefix(owner, "group:")
			if isGroupChat {
				groupID := runContext.RouteScope.GroupID
				if groupID == "" && strings.HasPrefix(owner, "group:") {
					groupID = strings.TrimPrefix(owner, "group:")
				}
				senderID := runContext.ActorUserID

				if e.GroupManager != nil && groupID != "" && !(noCatalog && noRecall) {
					groupStore, gErr := e.GroupManager.GetGroupStoreForPlatform(runContext.RouteScope.Platform, groupID)
					if gErr != nil {
						return fmt.Errorf("open group memory: %w", gErr)
					}
					if groupStore != nil {
						profile, pErr := groupStore.GetProfile()
						if pErr != nil {
							return fmt.Errorf("read group profile: %w", pErr)
						}
						var senderProfile *memory.MemberProfile
						if profile != nil {
							senderProfile = profile.GetMember(senderID)
							if memberPrompt := memory.MemberContextPrompt(senderProfile); memberPrompt != "" && !noRecall {
								systemPrompt += "\n\n" + memberPrompt
							}
						}

						if groupStore.CatalogStore() != nil && !noCatalog {
							catalogContext, cErr := groupStore.CatalogStore().FormatForGroupPrompt(groupID)
							if cErr != nil {
								return fmt.Errorf("read group memory catalog: %w", cErr)
							} else if catalogContext != "" {
								systemPrompt += "\n\n" + catalogContext
							}
						}

						if e.MemoryGateway != nil && !noRecall {
							lastUserMsg := extractLastUserMessage(messages)
							var raw []memory.MemoryEntry
							var sErr error
							if e.MemoryEmbeddings != nil {
								raw, sErr = e.MemoryEmbeddings.Search(ctx, memory.SearchScope{Type: memory.ScopeGroup, Platform: runContext.RouteScope.Platform, GroupID: groupID}, lastUserMsg, 20)
							} else {
								raw, sErr = groupStore.Search(lastUserMsg, 0)
							}
							if sErr != nil {
								if e.MemoryEmbeddings != nil {
									e.Log().Warn(logs.SYSTEM, fmt.Sprintf("群记忆向量召回失败，继续对话: %v", sErr))
									raw = nil
								} else {
									return fmt.Errorf("search group memory: %w", sErr)
								}
							}
							if len(raw) > 0 {
								filtered := e.MemoryGateway.FilterGroup(raw)
								if len(filtered) > 20 {
									filtered = filtered[:20]
								}
								if len(filtered) > 0 {
									groupMemContext := e.MemoryGateway.FormatForGroupContext(filtered, groupID, senderID, senderProfile)
									systemPrompt += "\n\n" + groupMemContext
									if recordRecall {
										if err := groupStore.RecordRecall(filtered); err != nil {
											return fmt.Errorf("record group memory recall: %w", err)
										}
									}
								}
							}
						}
					}
				}
				if e.MemoryReader != nil && e.MemoryGateway != nil && !(noCatalog && noRecall) {
					for _, scope := range runContext.MemoryReadScopes() {
						if scope.Type != memory.ScopePrivate {
							continue
						}
						if e.MemoryCatalog != nil && !noCatalog {
							catalogContext, err := e.MemoryCatalog.FormatForPrompt(scope.Owner)
							if err != nil {
								return fmt.Errorf("read sender memory catalog: %w", err)
							}
							if catalogContext != "" {
								systemPrompt += "\n\n" + catalogContext
							}
						}
						entries, err := e.SearchMemoryScope(ctx, scope, extractLastUserMessage(messages), nil)
						if err != nil {
							if e.MemoryEmbeddings != nil {
								e.Log().Warn(logs.SYSTEM, fmt.Sprintf("发言者用户记忆向量召回失败，继续对话: %v", err))
								continue
							}
							return fmt.Errorf("recall sender memory: %w", err)
						}
						entries = e.MemoryReader.Limit(entries)
						if len(entries) == 0 {
							continue
						}
						systemPrompt += "\n\n" + e.MemoryGateway.FormatForGroupUserContext(entries, scope.Owner)
						if recordRecall {
							if err := e.RecordMemoryScopeRecall(scope, entries); err != nil {
								return fmt.Errorf("record sender memory recall: %w", err)
							}
						}
					}
				}
			} else {
				if owner != "" && e.MemoryCatalog != nil && !noCatalog {
					catalogContext, err := e.MemoryCatalog.FormatForPrompt(owner)
					if err != nil {
						return fmt.Errorf("read memory catalog: %w", err)
					} else if catalogContext != "" {
						systemPrompt += "\n\n" + catalogContext
					}
				}

				// 召回 → 网关过滤 → 注入
				if owner != "" && e.MemoryReader != nil && e.MemoryGateway != nil && !noRecall {
					lastUserMsg := extractLastUserMessage(messages)
					var raw []memory.MemoryEntry
					var err error
					if e.MemoryEmbeddings != nil {
						raw, err = e.MemoryEmbeddings.Search(ctx, memory.SearchScope{Type: memory.ScopePrivate, Owner: owner}, lastUserMsg, 20)
					} else {
						raw, err = e.MemoryReader.Recall(ctx, lastUserMsg)
					}
					if err != nil {
						if e.MemoryEmbeddings != nil {
							e.Log().Warn(logs.SYSTEM, fmt.Sprintf("记忆向量召回失败，继续对话: %v", err))
							raw = nil
						} else {
							return fmt.Errorf("recall memory: %w", err)
						}
					}
					filtered := e.MemoryGateway.FilterPrivate(raw, owner)
					filtered = e.MemoryReader.Limit(filtered)
					if len(filtered) > 0 {
						memoryContext := e.MemoryGateway.FormatForPrivateContext(filtered, owner)
						systemPrompt += "\n\n" + memoryContext
						if recordRecall {
							if err := e.MemoryReader.RecordRecall(filtered); err != nil {
								return fmt.Errorf("record memory recall: %w", err)
							}
						}
					}
				}
			}

			return nil
		}()
		if memoryErr != nil {
			if !e.durableSessionsEnabled() {
				return e.memoryFailure("assemble memory context", memoryErr)
			}
			systemPrompt = basePrompt
			e.Log().Warn(logs.SYSTEM, "记忆数据库暂不可用，本轮使用会话上下文继续聊天；依赖数据库的记忆操作暂不可用")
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
					if e.ModelRouter != nil {
						if target, err := runContext.RouteSnapshot.Resolve(modelrouter.WorkloadDialogue, runContext.RouteScope); err == nil {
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

	return e.runLoopWithResult(ctx, messages)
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
	if e == nil || e.MemoryWriter == nil || session == nil || len(items) == 0 {
		return
	}
	minTurns := positiveIntEnv("MEMORY_EXTRACT_BATCH_MIN", 3, e.Scope)
	maxTurns := positiveIntEnv("MEMORY_EXTRACT_BATCH_MAX", 5, e.Scope)
	maxTurns = max(maxTurns, minTurns)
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

	type itemBatch struct {
		isGroup       bool
		groupID       string
		speakerID     string
		speakerName   string
		owner         string
		ownerType     memory.OwnerType
		route         core.RouteContext
		messages      []core.ChatMessage
		groupMessages []memory.GroupMessage
	}
	groups := make(map[string]*itemBatch)
	order := make([]string, 0)
	for _, item := range batch.Items {
		if item.ScopeType == memory.ScopeGroup || item.GroupID != "" {
			groupID := item.GroupID
			if groupID == "" && strings.HasPrefix(item.Owner, "group:") {
				groupID = strings.TrimPrefix(item.Owner, "group:")
			}
			key := "group\x00" + groupID + "\x00" + item.SpeakerID + "\x00" + item.Route.Platform
			group := groups[key]
			if group == nil {
				group = &itemBatch{
					isGroup:     true,
					groupID:     groupID,
					speakerID:   item.SpeakerID,
					speakerName: item.SpeakerName,
					route:       item.Route,
				}
				groups[key] = group
				order = append(order, key)
			}
			group.messages = append(group.messages, item.Message)
			sID := ""
			sName := ""
			if item.Message.Role == core.RoleUser {
				sID = item.SpeakerID
				sName = item.SpeakerName
			}
			group.groupMessages = append(group.groupMessages, memory.GroupMessage{
				MessageID:        item.MessageID,
				SenderID:         sID,
				Sender:           sName,
				Role:             string(item.Message.Role),
				Content:          fmt.Sprintf("%v", item.Message.Content),
				ImageDescription: item.ImageDescription,
				MediaDescription: item.MediaDescription,
			})
		} else {
			if item.Owner == "" {
				continue
			}
			key := "private\x00" + string(item.OwnerType) + "\x00" + item.Owner + "\x00" + item.Route.Platform + "\x00" + item.Route.GroupID
			group := groups[key]
			if group == nil {
				group = &itemBatch{
					isGroup:   false,
					owner:     item.Owner,
					ownerType: memory.NormalizeOwnerType(item.OwnerType),
					route:     item.Route,
				}
				groups[key] = group
				order = append(order, key)
			}
			group.messages = append(group.messages, item.Message)
		}
	}
	for _, key := range order {
		if !validator() {
			return
		}
		group := groups[key]
		if group.isGroup {
			if err := e.MemoryWriter.ExtractGroupMemories(ctx, group.groupID, group.route, group.groupMessages, memory.SourceExtract, validator); err != nil {
				if errors.Is(err, context.Canceled) || !validator() {
					return
				}
				if errors.Is(err, memory.ErrStorageUnavailable) {
					e.handleMemoryStorageError(err)
					return
				}
				e.Log().Warn(logs.SYSTEM, fmt.Sprintf("群聊批量提取记忆失败 (群: %s): %v", group.groupID, err))
			}
		} else {
			if err := e.MemoryWriter.ExtractByOwnerWithRouteContext(ctx, group.owner, group.ownerType, group.route, group.messages, validator); err != nil {
				if errors.Is(err, context.Canceled) || !validator() {
					return
				}
				if errors.Is(err, memory.ErrStorageUnavailable) {
					e.handleMemoryStorageError(err)
					return
				}
				e.Log().Warn(logs.SYSTEM, fmt.Sprintf("批量提取记忆失败 (owner: %s): %v", group.owner, err))
			}
		}
	}
}

func positiveIntEnv(name string, fallback int, scopes ...*runtimescope.Scope) int {
	scope := runtimescope.First(scopes)
	raw := strings.TrimSpace(scope.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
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

// runLoopWithResult executes the agent loop and reports terminal decisions and
// memory side effects. A stay_silent call must be the only tool call in its
// assistant response; conflicts are returned to the model for another choice.
func (e *Engine) runLoopWithResult(ctx context.Context, messages []ChatMessage) (result AgentRunResult) {
	memoryWritten := false
	var totalUsage core.Usage

	runCtx, hasRunCtx := RunContextFromContext(ctx)
	billingActive := e.billingEnabledFor(runCtx, hasRunCtx)
	startedTools := make(map[string]bool)
	defer func() {
		result.MemoryWritten = runCtx.Turn.memoryState(result.MemoryWritten || memoryWritten)
		if runCtx.Turn != nil {
			result.Transcript = completeInterruptedTranscript(messages, startedTools)
			for i := range result.Transcript {
				result.Transcript[i].dialogueAttachmentOrigin = false
			}
			runCtx.Turn.saveTranscript(result.Transcript)
		}
		if billingActive {
			if e.waitBilling(ctx, runCtx.Billing) {
				result.Usage = runCtx.Billing.Usage()
			}
		}
		if runCanceled(ctx) {
			result.Content = ""
			result.FinalMessage = nil
			result.Silent = true
			result.SilenceReason = "canceled"
			result.Error = context.Canceled
			result.LLMFailed = false
		}
	}()
	memoryWritten = runCtx.Turn.memoryState(false)
	modelName := e.ModelName
	if e.ModelRouter != nil {
		var snapshot *modelrouter.Snapshot
		if hasRunCtx {
			snapshot = runCtx.RouteSnapshot
		}
		if snapshot == nil {
			snapshot = e.ModelRouter.Snapshot()
		}
		target, err := snapshot.Resolve(modelrouter.WorkloadDialogue, runCtx.RouteScope)
		if err != nil {
			if errors.Is(err, modelrouter.ErrDisabled) {
				return AgentRunResult{Silent: true, SilenceReason: "route_disabled"}
			}
			return AgentRunResult{
				Content:   e.Log().ReportError(logs.LLM_RESPONSE, "LLM 响应失败：模型路由错误", err, runCtx.SessionID),
				Error:     err,
				LLMFailed: true,
			}
		}
		modelName = target.UpstreamModel
	}

	if err := e.activateRequestedSkill(ctx, messages); err != nil {
		return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "技能激活失败", err, runCtx.SessionID), Error: err}
	}

	if len(runCtx.DialogueAttachments) > 0 {
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "user" {
				messages = slices.Clone(messages)
				messages[i].dialogueAttachmentOrigin = true
				break
			}
		}
	}

	// 主循环
	maxIterations := e.EffectiveMaxIterations()
	baseMaxIterations := maxIterations
	addStickerIteration := func() {
		if maxIterations-baseMaxIterations < 4 {
			maxIterations++
		}
	}
	stickerEnforcing := false
	stickerAttempts := 0
	enforceStickerActivity := func() bool {
		return hasRunCtx && !runCtx.Mock && !runCtx.Proactive && e.stickerToolAvailable()
	}
	var specificReplyEchoes proactive.ReplyEchoGuard
	specificReplyDelivered := false
	refreshPromptPending := false
	var forcedSleepGuidance, toolActivity string
	validateIteration := func() *AgentRunResult {
		if runCanceled(ctx) {
			return &AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
		}
		if err := e.securityAccess(runCtx); err != nil {
			return &AgentRunResult{Silent: true, SilenceReason: "security_block", Error: err, Usage: totalUsage}
		}
		if runCanceled(ctx) {
			return &AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
		}
		if hasRunCtx && runCtx.SessionID != "" && runCtx.Epoch > 0 && e.SessionManager != nil {
			if sessCore, ok := e.SessionManager.Get(runCtx.SessionID); ok {
				if sess, isSess := sessCore.(*SessionContext); isSess && sess.Epoch() != runCtx.Epoch {
					return &AgentRunResult{Silent: true, SilenceReason: "epoch_changed", Error: errors.New("session epoch invalidated")}
				}
			}
		}
		return nil
	}
	for i := 0; i < maxIterations; i++ {
		if abort := validateIteration(); abort != nil {
			return *abort
		}
		// Backend-owned wait for "reply to bot + only @bot". It runs on the first pass only,
		// after every validity guard above, so an interrupted or stale turn never waits or records it.
		if i == 0 && hasRunCtx && runCtx.ReplyToBotMentionOnly {
			var abort *AgentRunResult
			forcedSleepGuidance, abort = e.runForcedMentionSleep(ctx)
			if abort != nil {
				abort.Usage = totalUsage
				abort.MemoryWritten = memoryWritten
				return *abort
			}
			// Like a model-issued time_sleep: messages that arrived during the wait are refreshed.
			refreshPromptPending = forcedSleepGuidance != ""
		}
		promptRefreshed := refreshPromptPending && runCtx.RefreshPrompt != nil
		if promptRefreshed {
			refreshed, err := runCtx.RefreshPrompt(ctx)
			if err != nil {
				return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "挂起后上下文刷新失败", err, runCtx.SessionID), Error: err, Usage: totalUsage}
			}
			messages = replaceCurrentPrompt(messages, refreshed.Content)
			mergeSecurityNotice(&runCtx, refreshed.SecurityNotice)
		}
		refreshPromptPending = false
		if i == 0 || promptRefreshed {
			toolActivity = e.toolActivityBlock(ctx, runCtx)
		}
		if i == 0 && forcedSleepGuidance != "" {
			if abort := validateIteration(); abort != nil {
				return *abort
			}
		}
		e.TotalMessagesProcessed.Add(1)
		iterationSummary := fmt.Sprintf("【第%d轮思考开始】", i+1)
		e.Log().InfoWithConsoleSummary(logs.SYSTEM, iterationSummary, iterationSummary)

		messages = frostAgentSystemMessages(messages)
		// 每一轮刷新当前有效工具集合（包含运行时热开关的 MCP 工具）
		if e.Skills != nil {
			skillMessages, skillErr := e.skillMessages(ctx, messages)
			if skillErr != nil {
				return AgentRunResult{Error: skillErr, Content: e.Log().ReportError(logs.SYSTEM, "技能上下文读取失败", skillErr, runCtx.SessionID), Usage: totalUsage}
			}
			messages = skillMessages
		}
		messages = e.messageGuidanceMessagesFor(messages, !(hasRunCtx && (runCtx.Proactive || runCtx.Awareness)))
		compactArchivedToolMessages(messages)
		// Attach trusted metadata only to the provider request and its trace.
		requestMessages := withToolActivity(messages, toolActivity)
		if forcedSleepGuidance != "" {
			requestMessages = slices.Insert(requestMessages, 1, ChatMessage{Role: "system", Content: forcedSleepGuidance})
		}
		if sess := e.promptTraceSession(ctx); sess != nil && !(hasRunCtx && (runCtx.Mock || runCtx.TempChat != nil)) {
			var system []string
			for _, message := range requestMessages {
				if message.Role == "system" {
					if content, ok := message.Content.(string); ok {
						system = append(system, content)
					}
				}
			}
			sess.SetLastPromptTrace(strings.Join(system, "\n\n"), modelName)
			var lastUser string
			for _, message := range requestMessages {
				if message.Role == "user" {
					// Overwrite on every user turn so an unrecognised content type
					// cannot leave the previous request's text behind.
					lastUser = userContentText(message.Content)
				}
			}
			var traceEpoch uint64
			if hasRunCtx {
				traceEpoch = runCtx.Epoch
			}
			sess.SetLastUserPromptAtEpoch(traceEpoch, lastUser)
		}
		modelTools := e.effectiveTools(ctx)
		if hasRunCtx && runCtx.Proactive {
			var proactiveTools []core.Tool
			for _, t := range modelTools {
				if e.isToolAllowedForProactive(t.Name) {
					if t.Name == "send_message" {
						if runCtx.Awareness {
							t.Description = "Send text and native mentions to the current conversation. No triggering message exists. Only known current-group member IDs may be mentioned; session changes, quotes, media and files are unavailable."
							t.Parameters = proactive.AwarenessParameters()
						} else {
							t.Description = proactive.SpecificReplyDescription
							t.Parameters = proactive.SpecificReplyParameters()
						}
					}
					proactiveTools = append(proactiveTools, t)
				}
			}
			modelTools = proactiveTools
		}
		if hasRunCtx && runCtx.TempChat != nil {
			modelTools = tempChatTools(modelTools, runCtx.TempChat)
		}
		modelTools = e.withoutUnavailableSubagentTool(modelTools, runCtx)
		toolCtx := context.WithValue(ctx, turnToolCatalogKey{}, modelTools)
		if hasRunCtx && runCtx.Proactive && !runCtx.Awareness && TurnHasTool(toolCtx, "inspect_message_image") {
			requestMessages = slices.Insert(requestMessages, 1, ChatMessage{Role: "system", Content: WrapRuntimeGuidance(proactive.ImageInspectionGuidance)})
		}

		// Build transient constraints from current availability so a disabled
		// tool cannot leave an impossible instruction in later model requests.
		coreMsgs := convertToCoreMessages(requestMessages)
		if len(runCtx.DialogueAttachments) > 0 {
			for j, message := range requestMessages {
				if message.dialogueAttachmentOrigin {
					if prompt, ok := message.Content.(string); ok {
						coreMsgs[j].Content = append([]core.ContentPart{{Type: string(core.ContentPartTypeText), Text: prompt}}, runCtx.DialogueAttachments...)
					}
					break
				}
			}
		}
		if enforceStickerActivity() {
			if notice := e.stickerActivityPrompt(); notice != "" {
				for j := len(coreMsgs) - 1; j >= 0; j-- {
					if coreMsgs[j].Role == core.RoleUser {
						switch content := coreMsgs[j].Content.(type) {
						case string:
							coreMsgs[j].Content = notice + "\n\n" + content
						case []core.ContentPart:
							parts := append([]core.ContentPart(nil), content...)
							textIndex := -1
							for k, part := range parts {
								if part.Type == string(core.ContentPartTypeText) {
									textIndex = k
									break
								}
							}
							if textIndex >= 0 {
								parts[textIndex].Text = notice + "\n\n" + parts[textIndex].Text
							} else {
								parts = append([]core.ContentPart{{Type: string(core.ContentPartTypeText), Text: notice}}, parts...)
							}
							coreMsgs[j].Content = parts
						}
						break
					}
				}
			}
			if interval, remaining, grace := e.stickerActivitySnapshot(); interval == 0 || grace > 0 || remaining == interval {
				stickerEnforcing = false
				stickerAttempts = 0
			} else if remaining == 0 {
				stickerEnforcing = true
			}
			if stickerEnforcing {
				coreMsgs = append(coreMsgs, core.ChatMessage{Role: core.RoleUser, Content: stickerEnforcementPrompt})
			}
		} else {
			stickerEnforcing = false
			stickerAttempts = 0
		}
		if hasRunCtx && runCtx.SecurityNotice != "" {
			noticeMsg := core.ChatMessage{
				Role:    core.RoleSystem,
				Content: runCtx.SecurityNotice,
			}
			if len(coreMsgs) > 0 && coreMsgs[0].Role == core.RoleSystem {
				coreMsgs = append([]core.ChatMessage{coreMsgs[0], noticeMsg}, coreMsgs[1:]...)
			} else {
				coreMsgs = append([]core.ChatMessage{noticeMsg}, coreMsgs...)
			}
		}

		// 检查上下文总 Token 是否超出模型硬上限 (包含 tools 定义开销)
		contextTokens, err := billing.EstimateMessagesTokens(coreMsgs, modelTools)
		if err != nil {
			contextTokens = billing.EstimateTokens(coreMsgs)
		}
		if contextTokens > MaxContextTokens {
			content := fmt.Sprintf("上下文长度 (%d tokens) 超出硬上限 (%d tokens)", contextTokens, MaxContextTokens)
			e.Log().WarnWithConsoleSummary(logs.SYSTEM, content, "上下文长度超出硬上限")
			return AgentRunResult{
				Content:       e.Log().ReportError(logs.SYSTEM, "上下文处理失败：对话上下文过长，超出模型处理上限", errors.New(content), runCtx.SessionID),
				MemoryWritten: memoryWritten,
				Usage:         totalUsage,
				Error:         fmt.Errorf("context tokens %d exceeded limit %d", contextTokens, MaxContextTokens),
			}
		}

		var reservationID string
		if billingActive {
			reservation, err := e.reserveLLMCall(e.Context(), runCtx, modelName, coreMsgs, modelTools, fmt.Sprintf("iter %d", i+1))
			if err != nil {
				return AgentRunResult{
					Content:       e.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), err, runCtx.SessionID),
					MemoryWritten: memoryWritten,
					Usage:         totalUsage,
					Error:         billingCause(err),
				}
			}
			if reservation.Insufficient {
				var replyMsg string
				if i == 0 {
					replyMsg = billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
				} else {
					replyMsg = "对话中断：" + billing.FormatInsufficientFundsMessage(reservation.BalanceMinor)
				}
				return AgentRunResult{
					Content:       e.Log().ReportError(logs.SYSTEM, replyMsg, billing.ErrInsufficientFunds, runCtx.SessionID),
					MemoryWritten: memoryWritten,
					Usage:         totalUsage,
					Error:         billing.ErrInsufficientFunds,
				}
			}
			reservationID = reservation.ID
		}

		// 调用 internal/llm 包向大模型发送 HTTP 请求
		chatReq := core.ChatRequest{
			Model:     modelName,
			Messages:  coreMsgs,
			Tools:     modelTools,
			MaxTokens: e.BillingConfig.MaxOutputTokens,
			Route: core.RouteContext{
				Platform: runCtx.RouteScope.Platform,
				GroupID:  runCtx.RouteScope.GroupID,
			},
			TraceID: runCtx.SessionID,
		}
		if sess := e.promptTraceSession(ctx); sess != nil && !(hasRunCtx && (runCtx.Mock || runCtx.TempChat != nil)) {
			sess.SetLastActualRequest(runCtx.Epoch, modelName, chatReq)
		}

		var callBilling *BillingRunState
		if billingActive {
			callBilling = runCtx.Billing
		}
		resp, err, commitErr := e.chatAndSettle(ctx, e.Provider, chatReq, reservationID, callBilling)
		if err != nil {
			return AgentRunResult{
				Content:       e.Log().ReportError(logs.LLM_RESPONSE, "LLM 响应失败："+llmErrorType(err), err, runCtx.SessionID),
				LLMFailed:     true,
				MemoryWritten: memoryWritten,
				Usage:         totalUsage,
				Error:         err,
			}
		}
		if runCanceled(ctx) {
			return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: context.Canceled}
		}

		if resp.Usage != nil {
			totalUsage.PromptTokens += resp.Usage.PromptTokens
			totalUsage.CompletionTokens += resp.Usage.CompletionTokens
			totalUsage.TotalTokens += resp.Usage.TotalTokens
		}

		// Map back to internal message for now to maintain compatibility
		responseMsg := &ChatMessage{
			Role:          string(resp.Message.Role),
			Content:       resp.Message.Content,
			ProviderState: resp.Message.ProviderState,
		}
		if len(resp.Message.ToolCalls) > 0 {
			responseMsg.ToolCalls = make([]ToolCall, len(resp.Message.ToolCalls))
			for j, tc := range resp.Message.ToolCalls {
				responseMsg.ToolCalls[j] = ToolCall{
					ID:   tc.ID,
					Type: tc.Type,
					Function: ToolCallFunction{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}
			}
		}

		if commitErr != nil && len(responseMsg.ToolCalls) > 0 {
			return AgentRunResult{Content: e.Log().ReportError(logs.SYSTEM, "计费结算失败：已终止后续工具执行", commitErr, runCtx.SessionID), MemoryWritten: memoryWritten, Usage: totalUsage, Error: commitErr}
		}

		if resp.OutputTruncated {
			text, _ := responseMsg.Content.(string)
			if len(responseMsg.ToolCalls) > 0 {
				// The output limit may have cut the batch short: none of it runs.
				// Only the text is kept, and the model is asked to try again.
				if strings.TrimSpace(text) != "" {
					messages = append(messages, ChatMessage{Role: string(core.RoleAssistant), Content: text})
				}
				messages = append(messages, ChatMessage{Role: string(core.RoleUser), Content: "系统提示：上一条回复达到了模型输出长度上限，其中的工具调用可能不完整，本批调用均未执行。请缩小单次输出后重新调用。"})
				continue
			}
			if strings.TrimSpace(text) == "" {
				// Thinking can exhaust the output budget before any visible answer.
				// Usage is already settled; do not retry an otherwise identical call.
				err := errors.New("model output reached the token limit before producing visible text")
				return AgentRunResult{
					Content:       e.Log().ReportError(logs.LLM_RESPONSE, "LLM 响应失败：模型达到输出长度上限，未能生成可见回复", err, runCtx.SessionID),
					LLMFailed:     true,
					MemoryWritten: memoryWritten,
					Usage:         totalUsage,
					Error:         err,
				}
			}
		}

		messages = append(messages, *responseMsg)
		startedTools = make(map[string]bool)
		if stickerEnforcing {
			if interval, remaining, grace := e.stickerActivitySnapshot(); !enforceStickerActivity() || interval == 0 || grace > 0 || remaining == interval {
				stickerEnforcing = false
				stickerAttempts = 0
			}
		}

		// 是否给出最终答案
		if len(responseMsg.ToolCalls) == 0 {
			contentStr, _ := responseMsg.Content.(string)
			outputBlocked := false
			if blocked, decision := e.securityEvaluate(runCtx, security.StageModelOutput, security.SourceModelOutput, contentStr, ""); blocked || decision.Action == security.WatchdogFilter {
				if decision.IsFailure {
					contentStr = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，模型输出已拦截", decision, runCtx.SessionID)
					e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出因安全审查服务异常被拦截: eval_id=%s", decision.EvaluationID))
					outputBlocked = true
				} else if decision.Action == security.WatchdogFilter && decision.SanitizedContent != "" {
					contentStr = decision.SanitizedContent
					e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制过滤脱敏: category=%s eval_id=%s", decision.Classification.Category, decision.EvaluationID))
				} else {
					contentStr = security.ReportRejection(e.Log(), "安全审查拦截：模型输出已拦截", decision, runCtx.SessionID)
					e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制拦截: reason=%s eval_id=%s", decision.Reason, decision.EvaluationID))
					outputBlocked = true
				}
			}
			if hasRunCtx && runCtx.Proactive {
				contentStr, _ = filterStickerMessages(contentStr)
				comparisonText, comparable := contentStr, true
				if runCtx.FinalReplyText != nil {
					comparisonText, comparable = runCtx.FinalReplyText(contentStr)
				}
				if !outputBlocked && comparable && specificReplyEchoes.IsDuplicate(comparisonText) {
					// Keep the successful tool delivery as the public answer. Both
					// adapters already finalize tool-only replies without resending.
					contentStr = ""
				}
			}
			messages[len(messages)-1].Content = contentStr
			if runCanceled(ctx) {
				messages = messages[:len(messages)-1]
				return AgentRunResult{Silent: true, Error: context.Canceled}
			}
			if isStandaloneAssistantSilentMarker(contentStr) {
				if stickerEnforcing && enforceStickerActivity() {
					// Treat an internal silence marker like any other missed enforcement attempt.
					contentStr = ""
				} else {
					e.Log().WarnWithConsoleSummary(logs.SYSTEM, "模型以纯文本返回内部静默标记，已按保持沉默处理", "模型以纯文本返回内部静默标记，已按保持沉默处理")
					return AgentRunResult{
						MemoryWritten:    memoryWritten,
						Silent:           true,
						StaySilentCalled: false,
						SilenceReason:    "provider_fallback",
						Usage:            totalUsage,
					}
				}
			}
			finalSticker := hasRunCtx && runCtx.AdapterID == "onebot" && hasStickerImage(contentStr)
			willSendFinalMessage := contentStr != "" || (hasRunCtx && runCtx.Billing != nil && runCtx.Billing.BillingActive)
			if enforceStickerActivity() && !outputBlocked {
				if strings.TrimSpace(contentStr) == ignoreEnforceStickerMarker && (stickerEnforcing || e.stickerNeededBeforeReply()) {
					messages = messages[:len(messages)-1]
					messages = appendStickerForgiveness(messages, i)
					e.grantStickerGrace()
					stickerEnforcing = false
					stickerAttempts = 0
					addStickerIteration()
					continue
				}
				if !finalSticker && (stickerEnforcing || (willSendFinalMessage && e.stickerNeededBeforeReply())) {
					stickerEnforcing = true
					stickerAttempts++
					if stickerAttempts >= 3 {
						messages = messages[:len(messages)-1]
						messages = appendStickerForgiveness(messages, i)
						e.grantStickerGrace()
						stickerEnforcing = false
						stickerAttempts = 0
					}
					addStickerIteration()
					continue
				}
			}
			e.Log().InfoWithConsoleSummary(logs.SYSTEM, "【智能体给出最终答案】", "【智能体给出最终答案】")
			return AgentRunResult{
				Content:       contentStr,
				FinalMessage:  &resp.Message,
				MemoryWritten: memoryWritten,
				OutputBlocked: outputBlocked,
				Usage:         totalUsage,
			}
		}

		// Check the entire batch before any executor can persist data or send
		// messages. A later forbidden call must not leave an earlier partial send.
		if hasRunCtx && runCtx.Proactive {
			specificReplyCalls := 0
			for _, tc := range responseMsg.ToolCalls {
				if tc.Function.Name == "send_message" {
					specificReplyCalls++
				}
				if !e.isToolAllowedForProactive(tc.Function.Name) ||
					(tc.Function.Name == "send_message" && (specificReplyDelivered || specificReplyCalls > 1 || !proactiveSendAllowed(runCtx, tc.Function.Arguments))) {
					e.Log().WarnWithConsoleSummary(logs.SYSTEM, fmt.Sprintf("主动回复批次包含禁止的工具调用 [%s]，整批静默终止", tc.Function.Name), "主动回复禁止副作用工具")
					// After a confirmed send, finish as a tool-only answer so the
					// adapters retain public history without sending anything else.
					return AgentRunResult{MemoryWritten: memoryWritten, Silent: !specificReplyDelivered, Usage: totalUsage}
				}
			}
		}

		if conflict := staySilentConflict(responseMsg.ToolCalls); conflict != "" {
			e.Log().WarnWithConsoleSummary(logs.TOOL, conflict, "工具调用冲突")
			for _, tc := range responseMsg.ToolCalls {
				messages = append(messages, ChatMessage{
					Role:       "tool",
					Content:    conflict,
					ToolCallID: tc.ID,
				})
			}
			if stickerEnforcing && enforceStickerActivity() {
				stickerAttempts++
				if stickerAttempts >= 3 {
					messages = appendStickerForgiveness(messages, i)
					e.grantStickerGrace()
					stickerEnforcing = false
					stickerAttempts = 0
				}
				addStickerIteration()
			}
			continue
		}

		for tcIndex := 0; tcIndex < len(responseMsg.ToolCalls); tcIndex++ {
			tc := responseMsg.ToolCalls[tcIndex]
			if runCanceled(ctx) {
				return AgentRunResult{Silent: true, Error: context.Canceled}
			}
			if err := ctx.Err(); err != nil {
				return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: err, Usage: totalUsage}
			}
			if hasRunCtx && runCtx.SessionID != "" && runCtx.Epoch > 0 && e.SessionManager != nil {
				if sessCore, ok := e.SessionManager.Get(runCtx.SessionID); ok {
					if sess, isSess := sessCore.(*SessionContext); isSess {
						if sess.Epoch() != runCtx.Epoch {
							return AgentRunResult{Silent: true, SilenceReason: "epoch_changed", Error: errors.New("session epoch invalidated"), Usage: totalUsage}
						}
					}
				}
			}
			if enforceStickerActivity() && tc.Function.Name == "send_message" && tcIndex+1 < len(responseMsg.ToolCalls) && responseMsg.ToolCalls[tcIndex+1].Function.Name == "send_sticker" {
				if e.stickerNeededBeforeReply() {
					stickerCall := responseMsg.ToolCalls[tcIndex+1]
					startedTools[tc.ID], startedTools[stickerCall.ID] = true, true
					textResult, stickerResult, archiveErr := e.deliverStickerPair(ctx, &runCtx, tc, stickerCall)
					if archiveErr != nil {
						return AgentRunResult{Error: archiveErr, MemoryWritten: memoryWritten, Usage: totalUsage}
					}
					if runCanceled(ctx) {
						return AgentRunResult{Silent: true, Error: context.Canceled}
					}
					messages = append(messages, textResult, stickerResult)
					tcIndex++
					continue
				}
			}
			if blocked, decision := e.securityEvaluate(runCtx, security.StageToolArgument, security.SourceToolArgument, tc.Function.Arguments, tc.Function.Name); blocked || decision.Action == security.WatchdogFilter {
				if decision.IsFailure {
					messages = append(messages, ChatMessage{Role: "tool", Content: security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，该工具调用已被阻止", decision, runCtx.SessionID), ToolCallID: tc.ID})
					e.Log().Warn(logs.SYSTEM, fmt.Sprintf("工具入参因安全审查服务异常被阻止: tool=%s eval_id=%s", tc.Function.Name, decision.EvaluationID))
				} else {
					messages = append(messages, ChatMessage{Role: "tool", Content: security.ReportRejection(e.Log(), "安全审查拦截：该工具调用已被阻止", decision, runCtx.SessionID), ToolCallID: tc.ID})
					e.Log().Warn(logs.SYSTEM, fmt.Sprintf("工具入参被安全控制拦截: tool=%s reason=%s eval_id=%s", tc.Function.Name, decision.Reason, decision.EvaluationID))
				}
				continue
			} else if decision.Action == security.WatchdogWarn && hasRunCtx {
				mergeSecurityNotice(&runCtx, decision.WarningNotice)
			}
			toolCallLog := formatToolCallLog(tc.Function.Name, tc.Function.Arguments)
			e.Log().InfoWithConsoleSummary(logs.TOOL, toolCallLog, "【智能体调用工具】"+tc.Function.Name, runCtx.SessionID)

			var toolResult string
			var execution core.ToolExecutionResult
			toolSucceeded := false
			toolErrored := false
			// 从 map 或 MCP Manager 中找到工具执行
			if tool, exists := e.findToolExecutor(tc.Function.Name); exists && !(hasRunCtx && tempChatToolBlocked(tc.Function.Name, runCtx.TempChat)) {
				var err error
				startedTools[tc.ID] = true
				execution, err = e.executeRecordedTool(withCurrentSecurityNotice(toolCtx, tc.Function.Name, runCtx), tool, tc)
				if errors.Is(err, errToolHistoryStorage) {
					return AgentRunResult{Error: err, MemoryWritten: memoryWritten, Usage: totalUsage}
				}
				if runCanceled(ctx) {
					if isMemoryWriteRequest(tc) {
						memoryWritten = true
					}
					return AgentRunResult{Silent: true, SilenceReason: "canceled", Error: ctx.Err(), Usage: totalUsage}
				}
				if tc.Function.Name == timesleep.ToolName && (err == nil || errors.Is(err, timesleep.ErrTimeout)) {
					refreshPromptPending = true
				}
				if err != nil {
					toolErrored = true
					if errors.Is(err, security.ErrBanUserSuccess) {
						if _, archiveErr := e.finishToolHistory(ctx, execution, err.Error(), false); archiveErr != nil {
							return AgentRunResult{Error: archiveErr}
						}
						if hasRunCtx && runCtx.Proactive {
							return AgentRunResult{
								MemoryWritten: memoryWritten,
								Silent:        true,
								Usage:         totalUsage,
							}
						}
						e.Log().WarnWithConsoleSummary(logs.SYSTEM, "Bot 自主封禁用户成功，终止思考循环", "Bot 封禁用户")
						return AgentRunResult{
							Content:       e.Log().ReportError(logs.SYSTEM, security.RejectGatewayMsg, err, runCtx.SessionID),
							MemoryWritten: memoryWritten,
							Banned:        true,
							Usage:         totalUsage,
						}
					}
					if IsToolErrorVisible(tc.Function.Name) {
						// send_rich_image 报错是模型可读、可行动的渲染/参数诊断，
						// 一律原文交给模型以便修正输入重试，不做 Ref_ID 遮蔽。
						toolResult = e.Log().ReportErrorVisible(logs.TOOL, "工具执行失败", err, runCtx.SessionID)
					} else if errors.Is(err, timesleep.ErrTimeout) {
						toolResult = e.Log().ReportError(logs.TOOL, "Timeout", err, runCtx.SessionID)
					} else if errors.Is(err, actionscat.ErrDisabled) {
						toolResult = e.Log().ReportError(logs.TOOL, "工具调用失败：ActionsCat 已被管理员禁用", err, runCtx.SessionID)
					} else {
						toolResult = e.Log().ReportError(logs.TOOL, "工具执行失败", fmt.Errorf("tool=%s: %w", tc.Function.Name, err), runCtx.SessionID)
					}
				} else {
					toolSucceeded = true
					toolResult = execution.Content
					if IsStaySilentTool(tc.Function.Name) {
						if stickerEnforcing && enforceStickerActivity() {
							toolResult = stickerEnforcementPrompt
						} else {
							e.Log().InfoWithConsoleSummary(logs.SYSTEM, "【智能体选择保持沉默】", "【智能体选择保持沉默】")
							if _, archiveErr := e.finishToolHistory(ctx, execution, toolResult, false); archiveErr != nil {
								return AgentRunResult{Error: archiveErr}
							}
							return AgentRunResult{
								MemoryWritten:    memoryWritten,
								Silent:           true,
								StaySilentCalled: true,
								SilenceReason:    "stay_silent",
								Usage:            totalUsage,
							}
						}
					}
					if execution.MemoryWritten {
						memoryWritten = true
					}
				}
			} else {
				toolResult = e.Log().ReportError(logs.TOOL, "工具调用失败：工具未找到", fmt.Errorf("tool=%s", tc.Function.Name), runCtx.SessionID)
			}

			// 单条工具结果过大保护
			fullToolResult := toolResult
			if len(toolResult) > MaxToolOutputBytes {
				largeOutputLog := fmt.Sprintf("工具 [%s] 输出过大 (%d 字节)，已截断至 %d 字节", tc.Function.Name, len(toolResult), MaxToolOutputBytes)
				e.Log().WarnWithConsoleSummary(logs.TOOL, largeOutputLog, "工具输出过大，已截断")
				cut := MaxToolOutputBytes
				for cut > 0 && !utf8.RuneStart(toolResult[cut]) {
					cut--
				}
				toolResult = toolResult[:cut] + "\n...(工具输出过长，已截断)"
			}

			historyRestricted := false
			// 报错原文会随历史记录（ForModel / read_tool_history）整段回到模型
			// 面前，安全审查必须覆盖完整报错文本；截断只决定模型当场看到的窗口。
			// 超出审查输入上限的尾部无法检查，历史保持受限，完整原文仅留在
			// 运营侧档案（record.Error / 日志）里。
			inspectBase := toolResult
			if toolErrored && fullToolResult != toolResult {
				if len(fullToolResult) <= security.MaxInspectionSize {
					inspectBase = fullToolResult
				} else {
					historyRestricted = true
				}
			}
			securityContent := inspectBase
			if execution.MessagePayload != "" && execution.MessagePayload != inspectBase && len(execution.MessagePayload) <= MaxToolOutputBytes {
				securityContent += "\n" + execution.MessagePayload
			}
			if execution.PlatformActionPayload != "" && execution.PlatformActionPayload != inspectBase && len(execution.PlatformActionPayload) <= MaxToolOutputBytes {
				securityContent += "\n" + execution.PlatformActionPayload
			}
			if blocked, decision := e.securityEvaluate(runCtx, security.StageToolResult, security.SourceToolResult, securityContent, tc.Function.Name); blocked || decision.Action == security.WatchdogFilter {
				historyRestricted = true
				toolResult = e.isolatedToolResult(tc.Function.Name, runCtx.SessionID, decision)
				toolSucceeded = false
			} else if decision.Action == security.WatchdogWarn && hasRunCtx {
				mergeSecurityNotice(&runCtx, decision.WarningNotice)
			}
			toolResultLog := formatToolResultLog(tc.Function.Name, toolResult)
			e.Log().InfoWithConsoleSummary(logs.TOOL, toolResultLog, "【工具执行结果】...")

			if toolSucceeded {
				stickerPayload := execution.MessagePayload
				if execution.PlatformActionPayload != "" {
					stickerPayload = platformActionMessagePayload(execution.PlatformActionPayload)
				}
				deliverySticker := hasStickerImage(stickerPayload)
				if enforceStickerActivity() && stickerPayload != "" && !deliverySticker {
					if e.stickerNeededBeforeReply() {
						toolResult = WrapRuntimeGuidance("表情包额度已到期，请先发送表情包或输出 <ignore_enforce_sticker /> 请求宽容。")
						var archiveErr error
						toolResult, archiveErr = e.finishToolHistory(ctx, execution, toolResult, historyRestricted)
						if archiveErr != nil {
							return AgentRunResult{Error: archiveErr}
						}
						messages = append(messages, ChatMessage{Role: "tool", Content: toolResult, ToolCallID: tc.ID, ToolHistoryRefID: execution.HistoryRefID})
						continue
					}
				}
				var delivered, deliveryText bool
				toolResult, delivered, deliveryText = e.deliverToolResult(ctx, tc.Function.Name, execution, toolResult)
				if delivered && hasRunCtx && runCtx.Proactive && tc.Function.Name == "send_message" {
					specificReplyDelivered = true
					specificReplyEchoes.Record(execution.MessagePayload)
				}
				if deliveryText {
					// 投递返回的文本（错误诊断，或适配器以 nil error 返回的结构化结果）
					// 产生于结果审查之后：先收敛到模型可见窗口，再过一遍结果安全审查，
					// 通过后才允许进入模型上下文与历史记录；被拦下时记录保持受限。
					toolResult = truncateUTF8(toolResult, MaxToolOutputBytes, "\n...(工具输出过长，已截断)")
					if blocked, decision := e.securityEvaluateContext(ctx, runCtx, security.StageToolResult, security.SourceToolResult, toolResult, tc.Function.Name); blocked || decision.Action == security.WatchdogFilter {
						historyRestricted = true
						toolResult = e.isolatedToolResult(tc.Function.Name, runCtx.SessionID, decision)
					} else if decision.Action == security.WatchdogWarn && hasRunCtx {
						mergeSecurityNotice(&runCtx, decision.WarningNotice)
					}
				}
			}

			if runCanceled(ctx) {
				return AgentRunResult{Silent: true, Error: context.Canceled}
			}
			var archiveErr error
			toolResult, archiveErr = e.finishToolHistory(ctx, execution, toolResult, historyRestricted)
			if archiveErr != nil {
				return AgentRunResult{Error: archiveErr}
			}
			toolMsg := ChatMessage{
				ToolHistoryRefID: execution.HistoryRefID,
				Role:             "tool",
				Content:          toolResult,
				ToolCallID:       tc.ID,
			}
			messages = append(messages, toolMsg)
		}
		if specificReplyDelivered && !runCtx.Awareness {
			// Finish the validated batch and its memory/transcript bookkeeping,
			// then keep the confirmed delivery as the complete public answer.
			// Awareness retains its existing continuation behavior.
			return AgentRunResult{MemoryWritten: memoryWritten, Usage: totalUsage}
		}
		if enforceStickerActivity() && (stickerEnforcing || e.stickerNeededBeforeReply()) {
			if interval, remaining, grace := e.stickerActivitySnapshot(); interval > 0 && grace == 0 && (remaining == 0 || stickerEnforcing) {
				if remaining == interval {
					// A sticker was sent in this batch; the quota is satisfied.
					stickerEnforcing = false
					stickerAttempts = 0
				} else if grace == 0 {
					stickerEnforcing = true
					stickerAttempts++
					if stickerAttempts >= 3 {
						messages = appendStickerForgiveness(messages, i)
						e.grantStickerGrace()
						stickerEnforcing = false
						stickerAttempts = 0
					}
					addStickerIteration()
				}
			}
		}
	}
	if hasRunCtx && runCtx.Proactive {
		return AgentRunResult{
			MemoryWritten: memoryWritten,
			Silent:        true,
			Error:         ErrMaxIterationsReached,
			Usage:         totalUsage,
		}
	}
	return AgentRunResult{
		Content:       e.Log().ReportError(logs.SYSTEM, "智能体运行失败：达到最大迭代次数，未能得出最终答案", ErrMaxIterationsReached, runCtx.SessionID),
		MemoryWritten: memoryWritten,
		Usage:         totalUsage,
	}
}

// isStandaloneAssistantSilentMarker prevents the internal history marker from
// leaking to adapters when a model imitates a previous silent assistant turn.
// Embedded references remain ordinary user-visible content.
func isStandaloneAssistantSilentMarker(content string) bool {
	return strings.TrimSpace(content) == AssistantSilentMarker
}

// staySilentConflict rejects ambiguous parallel tool batches before any tool
// executes. The terminal decision must be exclusive so the model cannot both
// request side effects and terminate the same assistant response.
func staySilentConflict(toolCalls []ToolCall) string {
	if len(toolCalls) <= 1 {
		return ""
	}
	for _, toolCall := range toolCalls {
		if IsStaySilentTool(toolCall.Function.Name) {
			return "工具调用冲突：stay_silent 必须单独调用，不能与其他工具同时使用；请重新选择要执行的动作"
		}
	}
	return ""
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
func (e *Engine) TrimSession(session *SessionContext, routes ...modelrouter.Scope) {
	if session == nil {
		return
	}
	limit := effectiveMaxHistory(e.SessionManager.MaxHistory, e.Scope)
	if e.GroupCompactor != nil && isPrivateConversation(session.ConversationID) && !session.IsMock() {
		route := modelrouter.Scope{Platform: "onebot"}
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

func (e *Engine) findToolExecutor(name string) (ToolExecutor, bool) {
	if e == nil {
		return nil, false
	}
	if tool, exists := e.ToolRegistry[name]; exists {
		if !e.ToolEnabled(name) {
			return nil, false
		}
		return tool, true
	}
	if e.MCPManager != nil {
		if adapter, ok := e.MCPManager.LookupAdapter(name); ok {
			return adapter, true
		}
	}
	return nil, false
}

type turnToolCatalogKey struct{}

// TurnHasTool reports whether this request advertised the named tool.
func TurnHasTool(ctx context.Context, name string) bool {
	catalog, _ := ctx.Value(turnToolCatalogKey{}).([]core.Tool)
	return slices.ContainsFunc(catalog, func(tool core.Tool) bool { return tool.Name == name })
}

// EffectiveTools returns the current effective tool definitions (builtins + enabled MCP tools).
func (e *Engine) EffectiveTools() []core.Tool {
	return e.effectiveTools(context.Background())
}

func (e *Engine) effectiveTools(ctx context.Context) []core.Tool {
	if e == nil {
		return nil
	}
	var modelTools []core.Tool
	if len(e.ToolRegistry) > 0 {
		for _, t := range e.ToolRegistry {
			if !e.ToolEnabled(t.Name()) {
				continue
			}
			if availability, ok := t.(interface{ IsEnabledForContext(context.Context) bool }); ok {
				if !availability.IsEnabledForContext(ctx) {
					continue
				}
			} else if availability, ok := t.(interface{ IsEnabled() bool }); ok && !availability.IsEnabled() {
				continue
			}
			modelTools = append(modelTools, core.Tool{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			})
		}
	}
	if e.MCPManager != nil {
		modelTools = append(modelTools, e.MCPManager.EffectiveTools()...)
	}
	sort.SliceStable(modelTools, func(i, j int) bool {
		return modelTools[i].Name < modelTools[j].Name
	})
	return modelTools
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
	return withRunContext(ctx, carried)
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
