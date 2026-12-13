package llm

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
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
	AssistantSilentMarker = "<assistant_silent />"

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
