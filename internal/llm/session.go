package llm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GroupCompactMessage represents a structured group chat message for compaction and prompt inspection.
type GroupCompactMessage struct {
	ToolHistoryRunID string `json:"tool_history_run_id,omitempty"` // Internal tool timeline, not a public bot reply.
	Role             string `json:"role"`                          // "user" | "assistant"
	Sender           string `json:"sender,omitempty"`              // Display name or nick
	SenderID         string `json:"sender_id,omitempty"`           // User ID or bot ID
	Content          string `json:"content"`                       // Message body (opaque payload)
	ImageDescription string `json:"image_description,omitempty"`   // Vision output kept separate from user text.
	MediaDescription string `json:"media_description,omitempty"`   // Audio/video transcription kept separate from user text.
	MessageID        string `json:"message_id,omitempty"`          // Message ID for deduplication
	Time             string `json:"time,omitempty"`                // Local "2006-01-02 15:04:05"; legacy records may hold only "15:04:05"
	// ImageKeys lists, per image placeholder in Content, the log-image key used for
	// console hover previews ("" when unavailable). Never sent to the model.
	ImageKeys []string `json:"-"`
	raw       string   `json:"-"` // Preserved raw string if ingested from text
}

// FormatDisplay renders the message as a single-line display string.
func (m GroupCompactMessage) FormatDisplay() string {
	if m.raw != "" {
		return m.raw
	}
	body := m.Content
	if m.ImageDescription != "" {
		body += " 【图片识别结果】：" + m.ImageDescription
	}
	if m.MediaDescription != "" {
		body += " 【音视频转述结果】：" + m.MediaDescription
	}
	if m.Role == "assistant" {
		botName := m.Sender
		if botName == "" {
			botName = "助手"
		}
		return fmt.Sprintf("[assistant] %s: %s", botName, body)
	}
	sender := m.Sender
	if sender == "" {
		sender = "user"
	}
	if m.SenderID != "" {
		return fmt.Sprintf("[user] %s (%s): %s", sender, m.SenderID, body)
	}
	return fmt.Sprintf("[user] %s: %s", sender, body)
}

// ParseGroupCompactMessage parses a text line into a GroupCompactMessage while preserving the raw text.
func ParseGroupCompactMessage(content string, messageID ...string) GroupCompactMessage {
	content = strings.TrimSpace(content)
	if content == "" {
		return GroupCompactMessage{}
	}

	var msgID string
	if len(messageID) > 0 {
		msgID = strings.TrimSpace(messageID[0])
	}
	if msgID == "" {
		if start := strings.Index(content, "[msg_"); start != -1 {
			if end := strings.Index(content[start:], "]"); end != -1 {
				msgID = content[start+1 : start+end]
			}
		}
	}

	role := "user"
	text := content

	if strings.HasPrefix(strings.ToLower(text), "[assistant]") {
		role = "assistant"
		text = strings.TrimSpace(text[len("[assistant]"):])
	} else if strings.HasPrefix(strings.ToLower(text), "[user]") {
		role = "user"
		text = strings.TrimSpace(text[len("[user]"):])
	}

	colonIdx := strings.Index(text, ":")
	if colonIdx != -1 {
		senderPart := strings.TrimSpace(text[:colonIdx])
		msgBody := strings.TrimSpace(text[colonIdx+1:])

		sender := senderPart
		var senderID string

		if openParen := strings.Index(senderPart, "("); openParen != -1 {
			if closeParen := strings.Index(senderPart[openParen:], ")"); closeParen != -1 {
				sender = strings.TrimSpace(senderPart[:openParen])
				senderID = strings.TrimSpace(senderPart[openParen+1 : openParen+closeParen])
			}
		}

		return GroupCompactMessage{
			Role:      role,
			Sender:    sender,
			SenderID:  senderID,
			Content:   msgBody,
			MessageID: msgID,
			raw:       content,
		}
	}

	return GroupCompactMessage{
		Role:      role,
		Content:   content,
		MessageID: msgID,
		raw:       content,
	}
}

type groupCompactItem struct {
	sequence uint64
	message  GroupCompactMessage
	staged   bool
}

// SummaryGroup maps the latest compact batch to the cumulative running summary
// produced after processing that batch. SessionContext retains only this latest
// bounded batch mapping; it is not a complete archive of all summarized source messages.
type SummaryGroup struct {
	Summary        string                `json:"summary"`
	MessageIDs     []string              `json:"message_ids,omitempty"`
	StartMessageID string                `json:"start_message_id,omitempty"`
	EndMessageID   string                `json:"end_message_id,omitempty"`
	StartIndex     int                   `json:"start_index,omitempty"`
	EndIndex       int                   `json:"end_index,omitempty"`
	Messages       []string              `json:"messages,omitempty"`
	StructuredMsgs []GroupCompactMessage `json:"structured_messages,omitempty"`
}

// GroupContextSnapshot captures an atomic point-in-time view of both the
// running summary and uncompacted recent messages from the same session state.
type GroupContextSnapshot struct {
	RunningSummary           string                `json:"running_summary"`
	RecentMessages           []string              `json:"recent_messages"`
	RecentStructuredMessages []GroupCompactMessage `json:"recent_structured_messages,omitempty"`
	SummaryGroups            []SummaryGroup        `json:"summary_groups,omitempty"`
	// CompactDisabled is set when the group is outside the group compact whitelist.
	// Such a snapshot carries no running summary; uncompacted recent messages are kept.
	CompactDisabled bool `json:"compact_disabled,omitempty"`
}

// GroupCompactSnapshot is an immutable batch sent to the asynchronous
// compactor. ThroughSequence lets the session commit only the messages covered
// by this summary while preserving messages that arrived during the LLM call.
type GroupCompactSnapshot struct {
	Summary         string
	Messages        []GroupCompactMessage
	MessageIDs      []string
	ThroughSequence uint64
	Generation      uint64
}

// SessionTurn forms a FIFO chain reserved in WebSocket arrival order. It is
// separate from the history mutex because a full LLM turn calls methods that
// briefly lock session state themselves.
type SessionTurn struct {
	wait            <-chan struct{}
	done            chan struct{}
	once            sync.Once
	epoch           uint64
	stagedGuard     *StagedGroupCompactGuard
	lane            *executionSequence
	ctx             context.Context
	cancel          context.CancelFunc
	previous        *SessionTurn // Queue links and sequence wait are protected by lane.mu.
	next            *SessionTurn
	inputIndex      int
	transcriptStart int
	durable         string
	messageSeq      uint64
	skillState      *SessionContext
	authorityMu     sync.Mutex
	session         *SessionContext
	completion      bool // Protected, transcript-free delivery turn.
	completionKey   string
}

func (t *SessionTurn) Wait() {
	if t == nil {
		return
	}
	if t.lane != nil {
		t.waitSequence(nil)
	} else if t.wait != nil {
		<-t.wait
	}
}

func (t *SessionTurn) Done() {
	if t != nil {
		t.once.Do(func() {
			if t.stagedGuard != nil {
				t.stagedGuard.Done()
			}
			t.finishSequence()
			close(t.done)
		})
	}
}

// AttachStagedGuard binds a staged group compact guard to this turn.
func (t *SessionTurn) AttachStagedGuard(g *StagedGroupCompactGuard) {
	if t != nil {
		t.stagedGuard = g
	}
}

// StagedGuard returns the attached staged guard, if any.
func (t *SessionTurn) StagedGuard() *StagedGroupCompactGuard {
	if t == nil {
		return nil
	}
	return t.stagedGuard
}

func (t *SessionTurn) Epoch() uint64 {
	if t == nil {
		return 0
	}
	return t.epoch
}

// IsValid reports whether this turn matches the session's current generation epoch.
func (t *SessionTurn) IsValid(s *SessionContext) bool {
	if t == nil || s == nil {
		return true
	}
	return t.epoch == s.Epoch()
}

// DeliveryFailure records a transient failure when an assistant response could not be delivered to the platform.
type DeliveryFailure struct {
	Platform string `json:"platform"`
	Action   string `json:"action"`
	RetCode  int    `json:"retcode"`
	Message  string `json:"message"`
	Wording  string `json:"wording"`
}

// FormatDeliveryContext renders the DeliveryFailure as an XML tag for prompt injection.
func (f *DeliveryFailure) FormatDeliveryContext() string {
	if f == nil {
		return ""
	}
	reason := strings.TrimSpace(f.Wording)
	if reason == "" {
		reason = strings.TrimSpace(f.Message)
	}
	if reason == "" && f.RetCode != 0 {
		reason = fmt.Sprintf("retcode %d", f.RetCode)
	}
	if reason == "" {
		reason = "unknown delivery error"
	}

	platform := strings.TrimSpace(f.Platform)
	if platform == "" {
		platform = "onebot"
	}

	return fmt.Sprintf("<delivery_context>\nYour previous assistant response was not delivered to the user/group.\nPlatform: %s\nReason: %s\nDo not assume the user saw or received that response.\n</delivery_context>", platform, reason)
}

// SessionContext 管理单个会话的上下文历史
type SessionContext struct {
	checkpoints        *sessionstate.Store
	checkpointRevision int64
	checkpointHash     [32]byte
	checkpointDeleted  bool
	checkpointReadErr  error
	mock               atomic.Bool // set only by trusted Direct Chat (mock) runs
	activeSkills       map[string]activeSkill
	ConversationID     string
	History            []ChatMessage
	CreatedAt          time.Time
	UpdatedAt          time.Time
	mu                 sync.Mutex // 保护单个会话的并发访问
	turnMu             sync.Mutex
	turnTail           chan struct{}
	resetMu            sync.Mutex // 串行化会话重置与在途屏障等待

	activeCancel           context.CancelFunc
	activeRunID            uint64
	sequences              map[string]*executionSequence
	epoch                  uint64
	subagentEpochCtx       context.Context
	subagentEpochCancel    context.CancelFunc
	subagentEpochRetired   bool // This object was removed, even if its key is recreated.
	nextExtractionID       uint64
	extractionCancels      map[uint64]context.CancelFunc
	extractionBarriers     map[uint64]*sessionExtractionBarrier
	historySeq             []uint64
	nextMsgSeq             uint64
	privateCompacting      bool
	privateCompactID       uint64
	privateCompact         *privateCompactInspection
	privateCompactReserved bool

	groupCompactSummary     string
	groupCompactBuffer      []groupCompactItem
	groupCompactSequence    uint64
	groupCompactGeneration  uint64
	groupSummaryGroups      []SummaryGroup
	prevGroupCompactSummary string
	prevGroupSummaryGroups  []SummaryGroup
	lastCommittedMessageIDs []string
	lastCommittedSenderIDs  []string
	groupDistillBarriers    map[uint64]*groupDistillationBarrier
	nextGroupDistillID      uint64
	validCommittedSources   map[uint64]committedSourceInfo
	revokedMessageIDs       map[string]struct{}
	groupStore              *memory.GroupStore
	scope                   *runtimescope.Scope
	pendingTurns            [][]memory.PendingExtractionItem
	extractionThreshold     int
	deliveryFailure         *DeliveryFailure
	botLoopTurns            map[string]int
	botLoopConfig           string
	botLoopTail             chan struct{}
	botLoopEpoch            uint64

	// lastSystemPrompt records the dynamically-assembled system prompt from the
	// most recent real LLM call (time label + dialogue + memory catalog + recalled
	// memories). Empty until the first LLM request for this session.
	lastSystemPrompt  string
	lastActualRequest json.RawMessage
	lastRequestAt     time.Time
	// lastUserPrompt is the user-role content actually sent in the most recent
	// request, including adapter-injected <response_context> guidance.
	lastUserPrompt string
	lastModelName  string
	groupName      string
}

// GroupName returns the cached group name for this session, if any.
// MarkMock flags the session as produced by a Direct Chat (mock) run. The flag
// is set from the trusted RunContext, never derived from the session ID.
func (s *SessionContext) MarkMock() { s.mock.Store(true) }

// IsMock reports whether the session was produced by a Direct Chat run.
func (s *SessionContext) IsMock() bool { return s != nil && s.mock.Load() }

func (s *SessionContext) GroupName() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.groupName
}

// SetGroupName updates the cached group name for this session.
func (s *SessionContext) SetGroupName(name string) {
	name = strings.TrimSpace(name)
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.groupName = name
}

// BotLoopObservation reserves the sender's position before asynchronous ingress checks.
type BotLoopObservation struct {
	session      *SessionContext
	senderID     string
	marked       bool
	config       string
	explicitWake bool
	epoch        uint64
	previous     <-chan struct{}
	done         chan struct{}
	once         sync.Once
	exceeded     bool
	admitted     bool
}

// BeginBotLoop records ingress order across connections sharing a session.
// Only an eligible, unmarked sender's explicit wake restores Bot budgets.
func (s *SessionContext) BeginBotLoop(senderID string, marked bool, config string, explicitWake ...bool) *BotLoopObservation {
	if s == nil || senderID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	observation := &BotLoopObservation{
		session: s, senderID: senderID, marked: marked, config: config,
		epoch: s.botLoopEpoch, previous: s.botLoopTail, done: make(chan struct{}),
		explicitWake: len(explicitWake) > 0 && explicitWake[0],
	}
	s.botLoopTail = observation.done
	return observation
}

// Finish settles an ingress event after policy and routing decisions are known.
// Every reserved event must be finished, including events rejected before dialogue.
func (o *BotLoopObservation) Finish(eligible bool, limit int) bool {
	exceeded, _ := o.FinishWithAdmission(eligible, limit, nil)
	return exceeded
}

// FinishWithAdmission keeps admission and the candidate bot-loop state in the
// same ingress order. Rejected admission leaves budget/configuration state
// unchanged. admit must not wait for another observation on this session.
func (o *BotLoopObservation) FinishWithAdmission(eligible bool, limit int, admit func(exceeded bool) bool) (bool, bool) {
	if o == nil {
		return false, admit == nil || admit(false)
	}
	o.once.Do(func() {
		if o.previous != nil {
			<-o.previous
		}
		s := o.session
		s.mu.Lock()
		if o.epoch == s.botLoopEpoch {
			turns := s.botLoopTurns
			if s.botLoopConfig != o.config || (!o.marked && o.explicitWake && eligible) {
				turns = nil
			}
			count := turns[o.senderID]
			if o.marked && eligible {
				o.exceeded = limit > 0 && count >= limit
				if !o.exceeded {
					count++
				}
			}
			o.admitted = admit == nil || admit(o.exceeded)
			if o.admitted {
				// Commit map changes only after admission, including cooldown checks.
				if o.marked && eligible {
					if turns == nil {
						turns = make(map[string]int)
					}
					turns[o.senderID] = count
				}
				s.botLoopConfig, s.botLoopTurns = o.config, turns
			}
		}
		s.unlockCheckpoint()
		close(o.done)
	})
	return o.exceeded, o.admitted
}

// ObserveBotLoop applies a synchronous observation, used when no ingress checks are pending.
func (s *SessionContext) ObserveBotLoop(senderID string, marked, eligible bool, limit int, config string, explicitWake ...bool) bool {
	return s.BeginBotLoop(senderID, marked, config, explicitWake...).Finish(eligible, limit)
}

// SetDeliveryFailure records a transient delivery failure on the session.
func (s *SessionContext) SetDeliveryFailure(failure DeliveryFailure) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.deliveryFailure = &failure
}

// TakeDeliveryFailure atomically retrieves and clears the pending delivery failure.
func (s *SessionContext) TakeDeliveryFailure() *DeliveryFailure {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if s.deliveryFailure == nil {
		return nil
	}
	f := s.deliveryFailure
	s.deliveryFailure = nil
	return f
}

// SetLastPromptTrace records the system prompt and model used in the most recent LLM call.
func (s *SessionContext) SetLastPromptTrace(systemPrompt, modelName string) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.lastSystemPrompt = systemPrompt
	s.lastModelName = modelName
}

// SetLastUserPrompt records the user-role segment of the most recent request.
// SetLastUserPromptAtEpoch records the request user segment only while the run
// still belongs to the session epoch, so a run that crosses /reset cannot
// repopulate the inspector with stale content. Epoch 0 skips the check.
func (s *SessionContext) SetLastUserPromptAtEpoch(epoch uint64, userPrompt string) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if epoch != 0 && s.epoch != epoch {
		return
	}
	s.lastUserPrompt = userPrompt
}

// LastUserPrompt returns the user-role segment of the most recent request.
func (s *SessionContext) LastUserPrompt() string {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.lastUserPrompt
}

// LastPromptTrace returns the system prompt and model from the most recent LLM call.
// Returns empty strings if no request has been made yet.
func (s *SessionContext) LastPromptTrace() (systemPrompt, modelName string) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.lastSystemPrompt, s.lastModelName
}

// ReserveTurn appends one complete dialogue turn to this session's FIFO chain.
func (s *SessionContext) ReserveTurn() *SessionTurn {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	turn := &SessionTurn{wait: s.turnTail, done: make(chan struct{}), epoch: s.Epoch(), session: s}
	if s.RecoveryError() != nil {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		turn.ctx, turn.cancel = ctx, cancel
	}
	s.turnTail = turn.done
	return turn
}

// Epoch returns the current generation epoch of the session.
func (s *SessionContext) Epoch() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if s.epoch == 0 {
		s.epoch = 1
	}
	return s.epoch
}

// BeginRun attaches a cancellable context to this session's currently active execution.
// If another run was active, it is cancelled first.
// The returned cleanup function must be called when the run ends.
func (s *SessionContext) BeginRun(parentCtx context.Context) (context.Context, uint64, func()) {
	if s == nil {
		return parentCtx, 0, func() {}
	}
	if s.RecoveryError() != nil {
		ctx, cancel := context.WithCancel(parentCtx)
		cancel()
		return ctx, 0, cancel
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()

	if s.activeCancel != nil {
		s.activeCancel()
		s.activeCancel = nil
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s.activeCancel = cancel
	s.activeRunID++
	runID := s.activeRunID
	if s.epoch == 0 {
		s.epoch = 1
	}
	currentEpoch := s.epoch

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.unlockCheckpoint()
			cancel()
			if s.activeRunID == runID {
				s.activeCancel = nil
			}
		})
	}

	return ctx, currentEpoch, cleanup
}

// CancelActiveRun immediately aborts any in-flight execution context for this session.
func (s *SessionContext) CancelActiveRun() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.cancelSequencesLocked()
	if s.activeCancel != nil {
		s.activeCancel()
		s.activeCancel = nil
	}
}

type barrierState int

const (
	barrierPending barrierState = iota
	barrierWriting
	barrierDone
	barrierAborted
)

type sessionExtractionBarrier struct {
	sess       *SessionContext
	epoch      uint64
	ctx        context.Context
	mu         sync.Mutex
	state      barrierState
	aborted    bool
	done       chan struct{}
	doneClosed bool
}

var _ core.ExtractionCommitBarrier = (*sessionExtractionBarrier)(nil)

func (b *sessionExtractionBarrier) closeDoneLocked() {
	if !b.doneClosed && b.done != nil {
		b.doneClosed = true
		close(b.done)
	}
}

func (b *sessionExtractionBarrier) IsValid() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.aborted {
		return false
	}
	if b.state != barrierPending && b.state != barrierWriting {
		return false
	}
	if b.ctx != nil && b.ctx.Err() != nil {
		return false
	}
	if b.sess != nil && b.sess.Epoch() != b.epoch {
		return false
	}
	return true
}

func (b *sessionExtractionBarrier) TryBeginCommit() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state != barrierPending {
		return false
	}
	if b.aborted || (b.ctx != nil && b.ctx.Err() != nil) || (b.sess != nil && b.sess.Epoch() != b.epoch) {
		b.state = barrierAborted
		b.closeDoneLocked()
		return false
	}
	b.state = barrierWriting
	return true
}

func (b *sessionExtractionBarrier) EndCommit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case barrierWriting:
		b.closeDoneLocked()
		if b.aborted || (b.ctx != nil && b.ctx.Err() != nil) || (b.sess != nil && b.sess.Epoch() != b.epoch) {
			b.state = barrierAborted
		} else {
			b.state = barrierPending
			b.done = make(chan struct{})
			b.doneClosed = false
		}
	case barrierPending:
		b.state = barrierDone
		b.closeDoneLocked()
	}
}

func (b *sessionExtractionBarrier) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case barrierPending, barrierWriting:
		b.state = barrierDone
		b.closeDoneLocked()
	}
}

func (b *sessionExtractionBarrier) AbortAndWait() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.aborted = true
	if b.state == barrierWriting {
		ch := b.done
		b.mu.Unlock()
		<-ch
		return
	}
	b.state = barrierAborted
	b.closeDoneLocked()
	b.mu.Unlock()
}

func (b *sessionExtractionBarrier) IsTerminated() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == barrierDone || b.state == barrierAborted
}

type committedSourceInfo struct {
	sequence   uint64
	messageIDs []string
	senderIDs  []string
}

type groupDistillationBarrier struct {
	sess       *SessionContext
	snapshot   GroupCompactSnapshot
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	state      barrierState
	aborted    bool
	done       chan struct{}
	doneClosed bool
}

var _ core.ExtractionCommitBarrier = (*groupDistillationBarrier)(nil)

func (b *groupDistillationBarrier) closeDoneLocked() {
	if !b.doneClosed && b.done != nil {
		b.doneClosed = true
		close(b.done)
	}
}

func (b *groupDistillationBarrier) IsValid() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.aborted {
		return false
	}
	if b.state != barrierPending && b.state != barrierWriting {
		return false
	}
	if b.ctx != nil && b.ctx.Err() != nil {
		return false
	}
	return true
}

func (b *groupDistillationBarrier) TryBeginCommit() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state != barrierPending {
		return false
	}
	if b.aborted || (b.ctx != nil && b.ctx.Err() != nil) {
		b.state = barrierAborted
		b.closeDoneLocked()
		return false
	}
	b.state = barrierWriting
	return true
}

func (b *groupDistillationBarrier) EndCommit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case barrierWriting:
		b.closeDoneLocked()
		if b.aborted || (b.ctx != nil && b.ctx.Err() != nil) {
			b.state = barrierAborted
		} else {
			b.state = barrierDone
		}
	case barrierPending:
		b.state = barrierDone
		b.closeDoneLocked()
	}
}

func (b *groupDistillationBarrier) AbortAndWait() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.aborted = true
	if b.cancel != nil {
		b.cancel()
	}
	if b.state == barrierWriting {
		ch := b.done
		b.mu.Unlock()
		<-ch
		return
	}
	b.state = barrierAborted
	b.closeDoneLocked()
	b.mu.Unlock()
}

// BeginGroupDistillation registers an active distillation barrier for a committed snapshot.
// The returned context contains the ExtractionCommitBarrier.
func (s *SessionContext) BeginGroupDistillation(parentCtx context.Context, snapshot GroupCompactSnapshot) (context.Context, core.ExtractionCommitBarrier, func()) {
	if s == nil {
		return parentCtx, nil, func() {}
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()

	// Validate snapshot against session-owned committed source state.
	// 1. Snapshot must have been committed via CommitGroupCompact.
	srcInfo, valid := s.validCommittedSources[snapshot.ThroughSequence]
	isRevoked := !valid

	// If source sequence matches, also verify message IDs align.
	if valid && len(srcInfo.messageIDs) > 0 && len(snapshot.MessageIDs) > 0 {
		if srcInfo.messageIDs[0] != snapshot.MessageIDs[0] {
			isRevoked = true
		}
	}

	// 2. Snapshot must not contain any explicitly revoked message.
	if !isRevoked && s.revokedMessageIDs != nil {
		for _, id := range snapshot.MessageIDs {
			if _, ok := s.revokedMessageIDs[id]; ok {
				isRevoked = true
				break
			}
		}
	}

	if isRevoked {
		ctx, cancel := context.WithCancel(parentCtx)
		cancel()
		barrier := &groupDistillationBarrier{
			sess:       s,
			snapshot:   snapshot,
			ctx:        ctx,
			cancel:     cancel,
			state:      barrierAborted,
			aborted:    true,
			done:       make(chan struct{}),
			doneClosed: true,
		}
		close(barrier.done)
		return ctx, barrier, func() {}
	}

	ctx, cancel := context.WithCancel(parentCtx)
	s.nextGroupDistillID++
	id := s.nextGroupDistillID

	barrier := &groupDistillationBarrier{
		sess:     s,
		snapshot: snapshot,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	if s.groupDistillBarriers == nil {
		s.groupDistillBarriers = make(map[uint64]*groupDistillationBarrier)
	}
	s.groupDistillBarriers[id] = barrier

	ctxWithBarrier := core.WithExtractionBarrier(ctx, barrier)

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			barrier.EndCommit()
			cancel()
			s.mu.Lock()
			delete(s.groupDistillBarriers, id)
			delete(s.validCommittedSources, snapshot.ThroughSequence)
			s.unlockCheckpoint()
		})
	}
	return ctxWithBarrier, barrier, cleanup
}

// SetGroupStore associates a GroupStore with this session context for reconciliation.
func (s *SessionContext) SetGroupStore(store *memory.GroupStore) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.groupStore = store
}

// GroupStore returns the associated GroupStore if any.
func (s *SessionContext) GroupStore() *memory.GroupStore {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.groupStore
}

// SetScope associates a runtimescope.Scope with this session context.
func (s *SessionContext) SetScope(scope *runtimescope.Scope) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.scope = scope
}

// Scope returns the associated runtimescope.Scope if any.
func (s *SessionContext) Scope() *runtimescope.Scope {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.scope
}

// BeginExtraction creates a cancellable context for background memory extraction bound to this session's current epoch.
// The returned cleanup function must be called when extraction completes.
func (s *SessionContext) BeginExtraction(parentCtx context.Context) (context.Context, uint64, func()) {
	if s == nil {
		return parentCtx, 0, func() {}
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()

	if s.epoch == 0 {
		s.epoch = 1
	}
	currentEpoch := s.epoch

	ctx, cancel := context.WithCancel(parentCtx)
	s.nextExtractionID++
	id := s.nextExtractionID
	if s.extractionCancels == nil {
		s.extractionCancels = make(map[uint64]context.CancelFunc)
	}
	s.extractionCancels[id] = cancel

	barrier := &sessionExtractionBarrier{
		sess:  s,
		epoch: currentEpoch,
		ctx:   ctx,
		done:  make(chan struct{}),
	}
	if s.extractionBarriers == nil {
		s.extractionBarriers = make(map[uint64]*sessionExtractionBarrier)
	}
	s.extractionBarriers[id] = barrier

	ctx = core.WithExtractionBarrier(ctx, barrier)

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			barrier.Close()
			cancel()
			s.mu.Lock()
			defer s.unlockCheckpoint()
			delete(s.extractionCancels, id)
			delete(s.extractionBarriers, id)
		})
	}

	return ctx, currentEpoch, cleanup
}

// CancelExtractions cancels all currently registered in-flight extraction contexts.
func (s *SessionContext) CancelExtractions() {
	if s == nil {
		return
	}
	s.resetMu.Lock()
	defer s.resetMu.Unlock()

	s.mu.Lock()
	for id, cancel := range s.extractionCancels {
		cancel()
		delete(s.extractionCancels, id)
	}
	type barrierEntry struct {
		id uint64
		b  *sessionExtractionBarrier
	}
	barriersToWait := make([]barrierEntry, 0, len(s.extractionBarriers))
	for id, b := range s.extractionBarriers {
		barriersToWait = append(barriersToWait, barrierEntry{id: id, b: b})
	}
	s.unlockCheckpoint()

	for _, entry := range barriersToWait {
		entry.b.AbortAndWait()
	}

	s.mu.Lock()
	for _, entry := range barriersToWait {
		if cur, ok := s.extractionBarriers[entry.id]; ok && cur == entry.b {
			delete(s.extractionBarriers, entry.id)
		}
	}
	s.unlockCheckpoint()
}

// ResetOptions controls how much session state a reset removes.
type ResetOptions struct {
	// ReserveCompact keeps the latest compact source batch for inspection while
	// clearing all active summary, history and prompt-window state.
	ReserveCompact bool
}

// ErrSessionRecovery marks a reset that could not start because an existing
// durable session could not be recovered. Callers must not treat its state as
// cleared or delete summary data on its behalf.
var ErrSessionRecovery = errors.New("session recovery failed before reset")

// ResetSession completely resets this session's state:
// 1. Cancels active in-flight execution context immediately.
// 2. Cancels in-flight automatic memory extraction contexts immediately.
// 3. Increments the epoch to invalidate in-flight or queued FIFO turns and extractions.
// 4. Clears history, rolling summary, uncompacted buffer/mappings, and pending memory turns.
// 5. Deletes persisted summary from groupsummary.Store on disk (if store is provided).
func (s *SessionContext) ResetSession(groupSummaryStore *groupsummary.Store) error {
	return s.ResetSessionWithOptions(groupSummaryStore, ResetOptions{})
}

// ResetSessionWithOptions resets the session and optionally retains the latest
// compact source batch as inspection-only state. Retained sources never remain
// part of the active running summary or model-visible history.
func (s *SessionContext) ResetSessionWithOptions(groupSummaryStore *groupsummary.Store, options ResetOptions) error {
	if s == nil {
		return nil
	}
	if err := s.RecoveryError(); err != nil {
		return fmt.Errorf("%w: %w", ErrSessionRecovery, err)
	}
	s.resetMu.Lock()
	defer s.resetMu.Unlock()

	s.mu.Lock()
	s.cancelSubagentEpochLocked()
	s.cancelSequencesLocked()
	s.sequences = nil
	if s.activeCancel != nil {
		s.activeCancel()
		s.activeCancel = nil
	}
	for id, cancel := range s.extractionCancels {
		cancel()
		delete(s.extractionCancels, id)
	}
	s.epoch++

	type barrierEntry struct {
		id uint64
		b  *sessionExtractionBarrier
	}
	barriersToWait := make([]barrierEntry, 0, len(s.extractionBarriers))
	for id, b := range s.extractionBarriers {
		barriersToWait = append(barriersToWait, barrierEntry{id: id, b: b})
	}

	var groupDistillBarriersToWait []*groupDistillationBarrier
	for id, b := range s.groupDistillBarriers {
		groupDistillBarriersToWait = append(groupDistillBarriersToWait, b)
		delete(s.groupDistillBarriers, id)
	}

	s.History = nil
	s.activeSkills = nil
	s.historySeq = nil
	if options.ReserveCompact {
		s.privateCompactReserved = s.privateCompact != nil
		if s.privateCompact != nil {
			// Keep only the source batch; the compressed summary is active
			// context-window state and must not remain as retained content.
			s.privateCompact.batch.Summary = ""
		}
	} else {
		s.privateCompact = nil
		s.privateCompactReserved = false
	}
	s.groupCompactSummary = ""
	s.groupCompactBuffer = nil
	if options.ReserveCompact {
		if len(s.groupSummaryGroups) > 0 {
			retained := cloneSummaryGroups(s.groupSummaryGroups)
			for i := range retained {
				retained[i].Summary = ""
			}
			s.groupSummaryGroups = retained
		}
	} else {
		s.groupSummaryGroups = nil
	}
	s.prevGroupCompactSummary = ""
	s.prevGroupSummaryGroups = nil
	s.lastCommittedMessageIDs = nil
	s.lastCommittedSenderIDs = nil
	// Committed snapshots from before this reset must not start distillation
	// after reset returns. Any already-registered barrier is aborted below.
	s.validCommittedSources = nil
	s.groupCompactGeneration++
	s.pendingTurns = nil
	s.extractionThreshold = 0
	s.deliveryFailure = nil
	s.botLoopTurns = nil
	s.botLoopConfig = ""
	s.botLoopTail = nil
	s.botLoopEpoch++
	s.lastSystemPrompt = ""
	s.lastActualRequest = nil
	s.lastRequestAt = time.Time{}
	s.lastModelName = ""
	s.lastUserPrompt = ""
	s.privateCompacting = false
	s.privateCompactID++
	s.UpdatedAt = time.Now()
	conversationID := s.ConversationID
	s.unlockCheckpoint()

	for _, entry := range barriersToWait {
		entry.b.AbortAndWait()
	}
	for _, b := range groupDistillBarriersToWait {
		b.AbortAndWait()
	}

	s.mu.Lock()
	for _, entry := range barriersToWait {
		if cur, ok := s.extractionBarriers[entry.id]; ok && cur == entry.b {
			delete(s.extractionBarriers, entry.id)
		}
	}
	s.unlockCheckpoint()

	if groupSummaryStore != nil && conversationID != "" {
		return groupSummaryStore.Delete(conversationID)
	}
	return nil
}

// PrivateCompactSnapshot captures messages to be summarized in private chat.
type PrivateCompactSnapshot struct {
	Messages  []ChatMessage
	Count     int
	Epoch     uint64
	LastSeq   uint64
	sequences []uint64
	id        uint64
}

var (
	ErrAlreadyCompacting = errors.New("压缩正在进行中，请勿重复触发。")
	ErrNothingToCompact  = errors.New("当前没有需要压缩的消息。")
)

// SnapshotPrivateCompact captures current history for private chat compaction.
func (s *SessionContext) SnapshotPrivateCompact() (PrivateCompactSnapshot, error) {
	if s == nil {
		return PrivateCompactSnapshot{}, errors.New("会话不可用")
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()

	if s.privateCompacting {
		return PrivateCompactSnapshot{}, ErrAlreadyCompacting
	}
	if len(s.History) == 0 {
		return PrivateCompactSnapshot{}, ErrNothingToCompact
	}

	if len(s.historySeq) != len(s.History) {
		s.historySeq = make([]uint64, len(s.History))
		for i := range s.History {
			s.nextMsgSeq++
			s.historySeq[i] = s.nextMsgSeq
		}
	}

	return s.snapshotPrivateCompactLocked(len(s.History)), nil
}

func (s *SessionContext) snapshotPrivateCompactLocked(count int) PrivateCompactSnapshot {
	s.privateCompacting = true
	s.privateCompactID++
	snapshotMsgs := cloneMessages(s.History[:count])
	var lastSeq uint64
	if count > 0 {
		lastSeq = s.historySeq[count-1]
	}

	return PrivateCompactSnapshot{
		Messages:  snapshotMsgs,
		Count:     count,
		Epoch:     s.epoch,
		LastSeq:   lastSeq,
		sequences: slices.Clone(s.historySeq[:count]),
		id:        s.privateCompactID,
	}
}

// CommitPrivateCompact commits a private chat summary, replacing the summarized messages
// while preserving messages that arrived during the compaction LLM call.
func (s *SessionContext) CommitPrivateCompact(snapshot PrivateCompactSnapshot, summary string) bool {
	if s == nil {
		return false
	}
	summary = strings.TrimSpace(summary)
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if snapshot.id != s.privateCompactID || !s.privateCompacting {
		return false
	}
	defer func() { s.privateCompacting = false }()

	if s.epoch != snapshot.Epoch {
		return false
	}
	if summary == "" {
		return false
	}

	if len(s.historySeq) != len(s.History) {
		s.historySeq = make([]uint64, len(s.History))
		for i := range s.History {
			s.nextMsgSeq++
			s.historySeq[i] = s.nextMsgSeq
		}
	}

	var remaining []ChatMessage
	var remainingSeq []uint64
	covered := make(map[uint64]ChatMessage, len(snapshot.sequences))
	for i, seq := range snapshot.sequences {
		covered[seq] = snapshot.Messages[i]
	}
	for i, seq := range s.historySeq {
		if source, exists := covered[seq]; exists {
			// Late delivery acknowledgements can extend an existing public reply.
			// Do not replace newer confirmed content with an older snapshot.
			if !reflect.DeepEqual(source, s.History[i]) {
				return false
			}
		} else {
			remaining = append(remaining, s.History[i])
			remainingSeq = append(remainingSeq, seq)
		}
	}

	newHistory := make([]ChatMessage, 0, 2+len(remaining))
	newHistory = append(newHistory,
		ChatMessage{Role: "user", Content: "[先前对话总结] " + summary},
		ChatMessage{Role: "assistant", Content: "了解，我已记住上述先前的对话背景。"},
	)
	newHistory = append(newHistory, remaining...)

	newSeq := make([]uint64, 2, len(newHistory))
	for i := range newSeq {
		s.nextMsgSeq++
		newSeq[i] = s.nextMsgSeq
	}
	// Retained inputs still belong to live execution lanes and delivery logs.
	// Their sequence handles must survive asynchronous compaction unchanged.
	newSeq = append(newSeq, remainingSeq...)

	s.History = newHistory
	s.historySeq = newSeq
	batch := SummaryGroup{Summary: summary, EndIndex: len(snapshot.Messages) - 1}
	for _, msg := range snapshot.Messages {
		item := historyInspectionMessage(msg)
		batch.StructuredMsgs = append(batch.StructuredMsgs, item)
		batch.Messages = append(batch.Messages, item.FormatDisplay())
	}
	s.privateCompact = &privateCompactInspection{
		summarySeq: newSeq[0],
		ackSeq:     newSeq[1],
		batch:      batch,
	}
	s.privateCompactReserved = false
	s.UpdatedAt = time.Now()
	return true
}

// privateCompactInspection retains only the latest successful batch in memory.
// Sequence handles distinguish injected context from user-authored lookalikes.
type privateCompactInspection struct {
	summarySeq uint64
	ackSeq     uint64
	batch      SummaryGroup
}

func (s *SessionContext) hasPrivateCompactLocked() bool {
	return s.privateCompact != nil && len(s.historySeq) == len(s.History) &&
		slices.Contains(s.historySeq, s.privateCompact.summarySeq)
}

// PrivateRunningSummary returns a committed summary still present in history.
func (s *SessionContext) PrivateRunningSummary() string {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if s.hasPrivateCompactLocked() {
		return s.privateCompact.batch.Summary
	}
	return ""
}

// SnapshotPrivateContext returns an atomic inspection view and the actual LLM
// history. It does not change compaction, persistence, or prompt assembly.
func (s *SessionContext) SnapshotPrivateContext(limit int) (GroupContextSnapshot, []ChatMessage) {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	var result GroupContextSnapshot
	compacted := s.hasPrivateCompactLocked()
	if s.privateCompact != nil && (compacted || s.privateCompactReserved) {
		batch := s.privateCompact.batch
		batch.Messages = slices.Clone(batch.Messages)
		batch.StructuredMsgs = slices.Clone(batch.StructuredMsgs)
		if compacted {
			result.RunningSummary = batch.Summary
		}
		result.SummaryGroups = []SummaryGroup{batch}
	}
	for i, msg := range s.History {
		if compacted && (s.historySeq[i] == s.privateCompact.summarySeq || s.historySeq[i] == s.privateCompact.ackSeq) {
			continue
		}
		result.RecentStructuredMessages = append(result.RecentStructuredMessages, historyInspectionMessage(msg))
	}
	if limit > 0 && len(result.RecentStructuredMessages) > limit {
		result.RecentStructuredMessages = result.RecentStructuredMessages[len(result.RecentStructuredMessages)-limit:]
	}
	for _, msg := range result.RecentStructuredMessages {
		result.RecentMessages = append(result.RecentMessages, msg.FormatDisplay())
	}
	return result, slices.Clone(s.History)
}

func historyInspectionMessage(msg ChatMessage) GroupCompactMessage {
	item := GroupCompactMessage{Role: msg.Role, Content: InspectionContent(msg.Content), ToolHistoryRunID: msg.ToolHistoryRunID, ImageKeys: msg.ImageKeys}
	if !msg.RecordedAt.IsZero() {
		item.Time = FormatMessageTime(msg.RecordedAt)
	}
	return item
}

// CancelPrivateCompact releases the private compaction lock if compaction fails.
func (s *SessionContext) CancelPrivateCompact(snapshots ...PrivateCompactSnapshot) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if len(snapshots) > 0 && snapshots[0].id != s.privateCompactID {
		return
	}
	s.privateCompacting = false
}

// IsPrivateCompacting reports whether private chat compaction is currently in flight.
func (s *SessionContext) IsPrivateCompacting() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.privateCompacting
}

// Lock 锁定会话
func (s *SessionContext) Lock() {
	s.mu.Lock()
}

// Unlock 解锁会话
func (s *SessionContext) Unlock() {
	s.unlockCheckpoint()
}

// Snapshot returns a copy of the messages while holding the session lock.
func (s *SessionContext) Snapshot() []ChatMessage {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	snapshot := make([]ChatMessage, len(s.History))
	for i, msg := range s.History {
		newMsg := msg

		// 1. 深拷贝 ToolCalls
		if len(msg.ToolCalls) > 0 {
			newMsg.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
			copy(newMsg.ToolCalls, msg.ToolCalls)
		}

		// 2. 深拷贝 Content (处理 any 类型中的切片)
		// 如果业务中使用了 []MessagePart，则需要进行拷贝
		// 注意：如果 MessagePart 未定义，此处会编译失败。
		// 但根据 PR 要求，我们需要处理这种潜在的切片类型。
		/*
			if msg.Content != nil {
				if v, ok := msg.Content.([]MessagePart); ok {
					newContent := make([]MessagePart, len(v))
					copy(newContent, v)
					newMsg.Content = newContent
				}
			}
		*/

		snapshot[i] = newMsg
	}
	return snapshot
}

// ReplaceMessages atomically replaces a session history with deep copy.
func (s *SessionContext) ReplaceMessages(messages []ChatMessage) {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	newMessages := make([]ChatMessage, len(messages))
	for i, msg := range messages {
		newMsg := msg
		// 1. 深拷贝 ToolCalls
		if len(msg.ToolCalls) > 0 {
			newMsg.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
			copy(newMsg.ToolCalls, msg.ToolCalls)
		}
		// 2. 深拷贝 Content
		/*
			if msg.Content != nil {
				if v, ok := msg.Content.([]MessagePart); ok {
					newContent := make([]MessagePart, len(v))
					copy(newContent, v)
					newMsg.Content = newContent
				}
			}
		*/
		newMessages[i] = newMsg
	}

	s.History = newMessages
	s.privateCompacting = false
	s.privateCompactID++
	s.privateCompactReserved = false
	s.historySeq = make([]uint64, len(newMessages))
	for i := range s.historySeq {
		s.nextMsgSeq++
		s.historySeq[i] = s.nextMsgSeq
	}
	s.UpdatedAt = time.Now()
}

// TrimHistory 只保留最近的 max 条消息，从头部丢弃更早的历史。
func (s *SessionContext) TrimHistory(max int) {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	if max <= 0 || len(s.History) <= max {
		return
	}
	trimmed := make([]ChatMessage, max)
	copy(trimmed, s.History[len(s.History)-max:])
	s.History = trimmed

	if len(s.historySeq) >= len(s.History) {
		trimmedSeq := make([]uint64, max)
		copy(trimmedSeq, s.historySeq[len(s.historySeq)-max:])
		s.historySeq = trimmedSeq
	} else {
		s.historySeq = make([]uint64, len(s.History))
		for i := range s.History {
			s.nextMsgSeq++
			s.historySeq[i] = s.nextMsgSeq
		}
	}
	s.UpdatedAt = time.Now()
}

// DropLastMessage removes the most recent message from history,
// for instance when a turn is cancelled or aborted due to an autonomous ban.
func (s *SessionContext) DropLastMessage() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if len(s.History) == 0 {
		return
	}
	s.History = s.History[:len(s.History)-1]
	if len(s.historySeq) > len(s.History) {
		s.historySeq = s.historySeq[:len(s.History)]
	}
	s.UpdatedAt = time.Now()
}

// DefaultMaxGroupCompactBufferSize 是未压缩消息缓冲区的兜底安全上限，
// 防止在上游 LLM 长时间不可用且海量消息涌入时发生内存泄漏。
const DefaultMaxGroupCompactBufferSize = 200

// AppendGroupCompactMessage appends one visible group message to the running
// compact buffer as committed. It accepts either a GroupCompactMessage, *GroupCompactMessage, or a string.
// The uncommitted buffer is capped at maxBufferSize (defaulting to DefaultMaxGroupCompactBufferSize if <= 0)
// to allow in-flight compactions to complete without eagerly dropping raw messages.
// Optional messageID can be provided to support deduplication with the triggering message.
func (s *SessionContext) AppendGroupCompactMessage(item any, maxBufferSize int, messageID ...string) int {
	_, bufLen := s.appendGroupCompactInternal(item, false, maxBufferSize, messageID...)
	return bufLen
}

// StageGroupCompactSlot appends one visible group message marked as staged and returns both the assigned sequence and buffer length.
func (s *SessionContext) StageGroupCompactSlot(item any, maxBufferSize int, messageID ...string) (uint64, int) {
	return s.appendGroupCompactInternal(item, true, maxBufferSize, messageID...)
}

// StageGroupCompactMessage appends one visible group message to the running
// compact buffer marked as staged (not eligible for compactor snapshot until promoted).
// It preserves ingress arrival ordering while isolating unconfirmed wake turns.
func (s *SessionContext) StageGroupCompactMessage(item any, maxBufferSize int, messageID ...string) int {
	_, bufLen := s.appendGroupCompactInternal(item, true, maxBufferSize, messageID...)
	return bufLen
}

func (s *SessionContext) appendGroupCompactInternal(item any, staged bool, maxBufferSize int, messageID ...string) (uint64, int) {
	var msg GroupCompactMessage
	switch v := item.(type) {
	case GroupCompactMessage:
		msg = v
		if len(messageID) > 0 && msg.MessageID == "" {
			msg.MessageID = strings.TrimSpace(messageID[0])
		}
	case *GroupCompactMessage:
		if v != nil {
			msg = *v
			if len(messageID) > 0 && msg.MessageID == "" {
				msg.MessageID = strings.TrimSpace(messageID[0])
			}
		}
	case string:
		msg = ParseGroupCompactMessage(v, messageID...)
	case fmt.Stringer:
		msg = ParseGroupCompactMessage(v.String(), messageID...)
	default:
		return 0, 0
	}

	if strings.TrimSpace(msg.Content) == "" {
		return 0, 0
	}
	if msg.Role == "" {
		msg.Role = "user"
	}
	if maxBufferSize <= 0 {
		maxBufferSize = DefaultMaxGroupCompactBufferSize
	}

	s.mu.Lock()
	defer s.unlockCheckpoint()

	s.groupCompactSequence++
	seq := s.groupCompactSequence
	s.groupCompactBuffer = append(s.groupCompactBuffer, groupCompactItem{
		sequence: seq,
		message:  msg,
		staged:   staged,
	})
	if len(s.groupCompactBuffer) > maxBufferSize {
		excess := len(s.groupCompactBuffer) - maxBufferSize
		// First pass: strictly evict committed entries first (oldest to newest)
		// to protect in-flight staged barriers from ordinary chatter bursts.
		dropped := 0
		w := 0
		for _, item := range s.groupCompactBuffer {
			if !item.staged && dropped < excess {
				dropped++
				continue
			}
			s.groupCompactBuffer[w] = item
			w++
		}
		for i := w; i < len(s.groupCompactBuffer); i++ {
			s.groupCompactBuffer[i] = groupCompactItem{}
		}
		s.groupCompactBuffer = s.groupCompactBuffer[:w]

		// Second pass: if the count of staged entries itself exceeds maxBufferSize
		// (e.g. under an upstream LLM stall where multiple wake turns arrive and queue up),
		// evict the oldest staged entries as a hard backpressure safety valve to enforce
		// the ceiling and prevent unbounded memory growth.
		if len(s.groupCompactBuffer) > maxBufferSize {
			stagedExcess := len(s.groupCompactBuffer) - maxBufferSize
			copy(s.groupCompactBuffer, s.groupCompactBuffer[stagedExcess:])
			for i := len(s.groupCompactBuffer) - stagedExcess; i < len(s.groupCompactBuffer); i++ {
				s.groupCompactBuffer[i] = groupCompactItem{}
			}
			s.groupCompactBuffer = s.groupCompactBuffer[:len(s.groupCompactBuffer)-stagedExcess]
		}
	}
	s.UpdatedAt = time.Now()
	return seq, len(s.groupCompactBuffer)
}

// StagedGroupCompactGuard guarantees exactly-once finalization for staged group compact sequence slots.
type StagedGroupCompactGuard struct {
	session   *SessionContext
	sequences []uint64
	messageID string
	senderID  string
	onPromote func()
	finalized atomic.Bool
}

// NewStagedGroupCompactGuard creates a guard that guarantees exactly-once finalization of a staged sequence slot.
func (s *SessionContext) NewStagedGroupCompactGuard(sequence uint64, messageID, senderID string, onPromote func()) *StagedGroupCompactGuard {
	var seqs []uint64
	if sequence > 0 {
		seqs = []uint64{sequence}
	}
	return &StagedGroupCompactGuard{
		session:   s,
		sequences: seqs,
		messageID: strings.TrimSpace(messageID),
		senderID:  strings.TrimSpace(senderID),
		onPromote: onPromote,
	}
}

// Sequence returns the primary internal buffer sequence bound to this guard slot.
func (g *StagedGroupCompactGuard) Sequence() uint64 {
	if g == nil || len(g.sequences) == 0 {
		return 0
	}
	return g.sequences[0]
}

// SetImageDescription attaches adapter-produced vision output to this guard's
// exact staged user slot. A dropped, promoted, or evicted slot cannot be revived.
func (g *StagedGroupCompactGuard) SetImageDescription(description string) bool {
	return g.setStagedUserField(description, func(message *GroupCompactMessage) {
		message.ImageDescription = description
	})
}

// SetMediaDescription attaches adapter-produced audio/video transcription to
// this guard's exact staged user slot, with the same revival rules as images.
func (g *StagedGroupCompactGuard) SetMediaDescription(description string) bool {
	return g.setStagedUserField(description, func(message *GroupCompactMessage) {
		message.MediaDescription = description
	})
}

func (g *StagedGroupCompactGuard) setStagedUserField(value string, apply func(*GroupCompactMessage)) bool {
	if g == nil || g.session == nil || g.Sequence() == 0 || value == "" {
		return false
	}
	g.session.mu.Lock()
	defer g.session.mu.Unlock()
	if g.finalized.Load() {
		return false
	}
	for i := range g.session.groupCompactBuffer {
		item := &g.session.groupCompactBuffer[i]
		if item.sequence == g.Sequence() && item.staged && item.message.Role == "user" {
			apply(&item.message)
			return true
		}
	}
	return false
}

// AddSequence binds an additional buffer slot (such as an intermediate assistant response) to this guard.
func (g *StagedGroupCompactGuard) AddSequence(seq uint64) {
	if g == nil || seq == 0 {
		return
	}
	if !slices.Contains(g.sequences, seq) {
		g.sequences = append(g.sequences, seq)
	}
}

// Sequences returns all internal buffer sequences bound to this guard.
func (g *StagedGroupCompactGuard) Sequences() []uint64 {
	if g == nil {
		return nil
	}
	return append([]uint64(nil), g.sequences...)
}

// MessageID returns the upstream message ID bound to this guard slot.
func (g *StagedGroupCompactGuard) MessageID() string {
	if g == nil {
		return ""
	}
	return g.messageID
}

// SenderID returns the sender ID bound to this guard slot.
func (g *StagedGroupCompactGuard) SenderID() string {
	if g == nil {
		return ""
	}
	return g.senderID
}

// StageGroupCompactWithGuard appends one visible group message marked as staged and returns an exactly-once finalization guard.
func (s *SessionContext) StageGroupCompactWithGuard(item any, maxBufferSize int, senderID string, onPromote func(), messageID ...string) (*StagedGroupCompactGuard, int) {
	var msgID string
	if len(messageID) > 0 {
		msgID = strings.TrimSpace(messageID[0])
	}
	seq, bufLen := s.appendGroupCompactInternal(item, true, maxBufferSize, msgID)
	guard := s.NewStagedGroupCompactGuard(seq, msgID, senderID, onPromote)
	return guard, bufLen
}

// Promote marks the staged message as committed, clearing the compaction barrier,
// and invokes any registered onPromote callback (e.g. triggering asynchronous compaction).
func (g *StagedGroupCompactGuard) Promote() bool {
	if g == nil || !g.finalized.CompareAndSwap(false, true) {
		return false
	}
	promoted := false
	if g.session != nil {
		for _, seq := range g.sequences {
			if g.session.PromoteGroupCompactSlot(seq, g.messageID) {
				promoted = true
			}
		}
	}
	if g.onPromote != nil {
		g.onPromote()
	}
	return promoted
}

// Drop permanently removes the staged message and invalidates in-flight compaction snapshots.
func (g *StagedGroupCompactGuard) Drop() bool {
	dropped, _ := g.DropChecked()
	return dropped
}

// DropChecked reports a failed durable purge to the caller.
func (g *StagedGroupCompactGuard) DropChecked() (bool, error) {
	if g == nil || !g.finalized.CompareAndSwap(false, true) {
		return false, nil
	}
	dropped := false
	if g.session != nil {
		if len(g.sequences) == 0 {
			return g.session.DropGroupCompactSlotChecked(0, g.messageID, g.senderID)
		}
		var dropErr error
		for i, seq := range g.sequences {
			messageID := ""
			if i == len(g.sequences)-1 {
				messageID = g.messageID
			}
			removed, err := g.session.DropGroupCompactSlotChecked(seq, messageID, g.senderID)
			dropped = dropped || removed
			dropErr = errors.Join(dropErr, err)
		}
		return dropped, dropErr
	}
	return false, nil
}

// Done ensures the staged message is finalized exactly once. If neither Promote nor Drop
// has been explicitly called, it defaults to Promote to ensure the compaction barrier is not leaked.
func (g *StagedGroupCompactGuard) Done() {
	if g == nil {
		return
	}
	g.Promote()
}

// PromoteGroupCompactSlot marks a specific staged message slot as committed.
// If sequence > 0, it targets strictly the exact slot matching sequence and staged == true.
// If sequence == 0 and messageID != "", it targets staged items matching messageID.
// If both sequence is 0 and messageID is empty, it returns false to ensure unverified
// staged messages are never prematurely committed.
func (s *SessionContext) PromoteGroupCompactSlot(sequence uint64, messageID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()

	msgID := strings.TrimSpace(messageID)
	if sequence == 0 && msgID == "" {
		return false
	}

	promoted := false
	for i := range s.groupCompactBuffer {
		if !s.groupCompactBuffer[i].staged {
			continue
		}
		if sequence > 0 {
			if s.groupCompactBuffer[i].sequence == sequence {
				s.groupCompactBuffer[i].staged = false
				promoted = true
			}
		} else if msgID != "" {
			if s.groupCompactBuffer[i].message.MessageID == msgID {
				s.groupCompactBuffer[i].staged = false
				promoted = true
			}
		}
	}
	if promoted {
		s.UpdatedAt = time.Now()
	}
	return promoted
}

// PromoteGroupCompactMessage marks staged messages matching messageID as committed.
// If messageID is empty, it returns false to prevent unverified staged turns from leaking.
func (s *SessionContext) PromoteGroupCompactMessage(messageID string) bool {
	msgID := strings.TrimSpace(messageID)
	if msgID == "" {
		return false
	}
	return s.PromoteGroupCompactSlot(0, msgID)
}

// AppendGroupCompactString parses a raw message string and appends it to the compact buffer.
func (s *SessionContext) AppendGroupCompactString(content string, maxBufferSize int, messageID ...string) int {
	return s.AppendGroupCompactMessage(content, maxBufferSize, messageID...)
}

// DropGroupCompactSlot removes group compact messages matching sequence (if > 0)
// or messageID (if sequence == 0 and messageID is non-empty).
// When sequence > 0, it removes strictly the exact staged slot without touching committed
// messages or other staged turns, even if they share the same upstream message ID.
// When sequence == 0 and messageID is empty, it returns false and never guesses or deletes
// any buffer items.
// It increments groupCompactGeneration to invalidate any in-flight compaction snapshot.
// If messageID is non-empty, it also rolls back summaries polluted by messageID, records
// messageID revocation, invalidates associated snapshot sources, aborts in-flight distillation barriers,
// and reconciles group store entries.
func (s *SessionContext) DropGroupCompactSlot(sequence uint64, messageID, senderID string) bool {
	dropped, _ := s.DropGroupCompactSlotChecked(sequence, messageID, senderID)
	return dropped
}

// DropGroupCompactSlotChecked reports durable purge failures to SQL callers.
func (s *SessionContext) DropGroupCompactSlotChecked(sequence uint64, messageID, senderID string) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()

	msgID := strings.TrimSpace(messageID)
	if sequence == 0 && msgID == "" {
		s.unlockCheckpoint()
		return false, nil
	}

	dropped := false

	if len(s.groupCompactBuffer) > 0 {
		var filtered []groupCompactItem
		if sequence > 0 {
			for _, item := range s.groupCompactBuffer {
				if item.staged && item.sequence == sequence {
					dropped = true
					continue
				}
				filtered = append(filtered, item)
			}
		} else if msgID != "" {
			for _, item := range s.groupCompactBuffer {
				if item.message.MessageID == msgID {
					dropped = true
					continue
				}
				filtered = append(filtered, item)
			}
		} else {
			filtered = s.groupCompactBuffer
		}
		s.groupCompactBuffer = filtered
	}

	// Check if the current committed summary was polluted by this specific message.
	// Only match by messageID to prevent historical mixed-sender batches from being discarded.
	hasPollution := false
	if msgID != "" {
		if slices.Contains(s.lastCommittedMessageIDs, msgID) {
			hasPollution = true
		}
		if !hasPollution {
			for _, grp := range s.groupSummaryGroups {
				if slices.Contains(grp.MessageIDs, msgID) {
					hasPollution = true
					break
				}
			}
		}
	}

	if hasPollution {
		s.groupCompactSummary = s.prevGroupCompactSummary
		s.groupSummaryGroups = s.prevGroupSummaryGroups
		s.prevGroupCompactSummary = ""
		s.prevGroupSummaryGroups = nil
		s.lastCommittedMessageIDs = nil
		s.lastCommittedSenderIDs = nil
		dropped = true
	}

	// Record revoked message ID in session state strictly when a valid message ID is provided.
	// Never blacklist the sender across turns.
	if msgID != "" {
		if s.revokedMessageIDs == nil {
			s.revokedMessageIDs = make(map[string]struct{})
		}
		s.revokedMessageIDs[msgID] = struct{}{}
	}

	// Invalidate any committed sources matching the dropped message ID.
	// Never invalidate snapshots containing different messages from the same sender.
	if msgID != "" && s.validCommittedSources != nil {
		for seq, src := range s.validCommittedSources {
			if slices.Contains(src.messageIDs, msgID) {
				delete(s.validCommittedSources, seq)
				dropped = true
			}
		}
	}

	// Identify which in-flight distillation barriers are affected by the dropped message ID.
	// Barriers whose snapshots do not contain this specific message are unaffected.
	var barriersToAbort []*groupDistillationBarrier
	if msgID != "" {
		for _, b := range s.groupDistillBarriers {
			if slices.Contains(b.snapshot.MessageIDs, msgID) {
				barriersToAbort = append(barriersToAbort, b)
			}
		}
	}

	s.groupCompactGeneration++
	s.UpdatedAt = time.Now()
	store := s.groupStore
	s.unlockCheckpoint()

	// Coordinate with commit boundary outside session lock: abort affected barriers and wait
	// if any barrier is actively writing, guaranteeing no stale quote writes persist.
	for _, b := range barriersToAbort {
		b.AbortAndWait()
	}

	// Reconcile and purge any affected distilled records in the group store before returning,
	// strictly scoped to this specific message ID. Never purge by sender.
	if store != nil && msgID != "" {
		if err := store.PurgeDistilledEntries(msgID); err != nil {
			return dropped || len(barriersToAbort) > 0, fmt.Errorf("purge distilled group memory: %w", err)
		}
	}

	return dropped || len(barriersToAbort) > 0, nil
}

// DropGroupCompactMessage removes group compact messages matching messageID (if non-empty).
// If messageID is empty, it returns false and never guesses or deletes any buffer items.
func (s *SessionContext) DropGroupCompactMessage(messageID, senderID string) bool {
	return s.DropGroupCompactSlot(0, messageID, senderID)
}

// DropGroupCompactMessageChecked reports durable purge failures to SQL callers.
func (s *SessionContext) DropGroupCompactMessageChecked(messageID, senderID string) (bool, error) {
	return s.DropGroupCompactSlotChecked(0, messageID, senderID)
}

// SnapshotGroupContext atomically retrieves the running summary and uncompacted recent messages
// from the same session state while holding the session lock.
func (s *SessionContext) SnapshotGroupContext(limit int, maxChars int, excludeMessageID string) GroupContextSnapshot {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	recentMessages := s.recentPendingGroupMessagesLocked(limit, maxChars, excludeMessageID)
	var summaryGroups []SummaryGroup
	// A retained source batch has no active running summary. It is inspector-only
	// state and must never be exposed to model paths such as proactive awareness.
	if s.groupCompactSummary != "" {
		summaryGroups = cloneSummaryGroups(s.groupSummaryGroups)
	}

	return GroupContextSnapshot{
		RunningSummary:           s.groupCompactSummary,
		RecentMessages:           recentMessages,
		RecentStructuredMessages: s.recentPendingStructuredGroupMessagesLocked(limit, maxChars, excludeMessageID),
		SummaryGroups:            summaryGroups,
	}
}

// SnapshotGroupContextForInspection returns the same bounded active window as
// SnapshotGroupContext, plus a retained source batch for admin inspection only.
func (s *SessionContext) SnapshotGroupContextForInspection(limit int, maxChars int, excludeMessageID string) GroupContextSnapshot {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return GroupContextSnapshot{
		RunningSummary:           s.groupCompactSummary,
		RecentMessages:           s.recentPendingGroupMessagesLocked(limit, maxChars, excludeMessageID),
		RecentStructuredMessages: s.recentPendingStructuredGroupMessagesLocked(limit, maxChars, excludeMessageID),
		SummaryGroups:            cloneSummaryGroups(s.groupSummaryGroups),
	}
}

func cloneSummaryGroups(groups []SummaryGroup) []SummaryGroup {
	if len(groups) == 0 {
		return nil
	}
	cloned := make([]SummaryGroup, len(groups))
	for i, group := range groups {
		group.MessageIDs = slices.Clone(group.MessageIDs)
		group.Messages = slices.Clone(group.Messages)
		group.StructuredMsgs = slices.Clone(group.StructuredMsgs)
		cloned[i] = group
	}
	return cloned
}

// recentPendingStructuredGroupMessagesLocked returns the same bounded recent
// message window as recentPendingGroupMessagesLocked while preserving trusted
// role/sender metadata. Callers can serialize these records without flattening
// untrusted multi-line content back into apparent chat-role boundaries.
func (s *SessionContext) recentPendingStructuredGroupMessagesLocked(limit int, maxChars int, excludeMessageID string) []GroupCompactMessage {
	if limit <= 0 || maxChars <= 0 || len(s.groupCompactBuffer) == 0 {
		return nil
	}

	excludeID := strings.TrimSpace(excludeMessageID)
	selected := make([]GroupCompactMessage, 0, min(limit, len(s.groupCompactBuffer)))
	totalChars := 0

	for i := len(s.groupCompactBuffer) - 1; i >= 0; i-- {
		item := s.groupCompactBuffer[i]
		if item.staged {
			continue
		}
		if excludeID != "" && item.message.MessageID != "" && item.message.MessageID == excludeID {
			continue
		}
		if len(selected) >= limit {
			break
		}

		message := item.message
		displayLen := len([]rune(message.FormatDisplay()))
		if totalChars >= maxChars {
			break
		}
		if totalChars+displayLen > maxChars {
			if len(selected) == 0 {
				contentRunes := []rune(message.Content)
				if maxChars < len(contentRunes) {
					message.Content = string(contentRunes[:maxChars])
				}
				remaining := max(0, maxChars-len([]rune(message.Content)))
				if imageRunes := []rune(message.ImageDescription); len(imageRunes) > remaining {
					message.ImageDescription = string(imageRunes[:remaining])
				}
				remaining = max(0, remaining-len([]rune(message.ImageDescription)))
				if mediaRunes := []rune(message.MediaDescription); len(mediaRunes) > remaining {
					message.MediaDescription = string(mediaRunes[:remaining])
				}
				message.raw = ""
				selected = append(selected, message)
			}
			break
		}

		totalChars += displayLen
		selected = append(selected, message)
	}

	if len(selected) == 0 {
		return nil
	}
	result := make([]GroupCompactMessage, len(selected))
	for i, j := 0, len(selected)-1; j >= 0; i, j = i+1, j-1 {
		result[i] = selected[j]
	}
	return result
}

// recentPendingGroupMessagesLocked extracts uncompacted messages while s.mu is already held.
func (s *SessionContext) recentPendingGroupMessagesLocked(limit int, maxChars int, excludeMessageID string) []string {
	if limit <= 0 || maxChars <= 0 || len(s.groupCompactBuffer) == 0 {
		return nil
	}

	excludeID := strings.TrimSpace(excludeMessageID)
	var selected []string
	totalChars := 0

	// Traverse from newest to oldest to prioritize latest messages
	for i := len(s.groupCompactBuffer) - 1; i >= 0; i-- {
		item := s.groupCompactBuffer[i]

		if item.staged {
			continue
		}

		if excludeID != "" && item.message.MessageID != "" && item.message.MessageID == excludeID {
			continue
		}

		if len(selected) >= limit {
			break
		}

		content := item.message.FormatDisplay()
		contentLen := len([]rune(content))

		if totalChars >= maxChars {
			break
		}

		if totalChars+contentLen > maxChars {
			if len(selected) == 0 {
				runes := []rune(content)
				if maxChars < len(runes) {
					content = string(runes[:maxChars])
				}
				selected = append(selected, content)
			}
			break
		}

		totalChars += contentLen
		selected = append(selected, content)
	}

	if len(selected) == 0 {
		return nil
	}

	// Reverse to restore chronological order (oldest -> newest)
	result := make([]string, len(selected))
	for i, j := 0, len(selected)-1; j >= 0; i, j = i+1, j-1 {
		result[i] = selected[j]
	}

	return result
}

// SnapshotGroupCompact returns a batch once bufferSize raw messages are ready.
// Only committed (unstaged) messages are eligible for compaction, stopping at the
// first staged message to preserve contiguous sequence ordering and ensure unconfirmed
// wake turns cannot enter an in-flight compactor.
// It does not mutate session state; CommitGroupCompact performs the atomic
// replacement after the asynchronous summary succeeds.
func (s *SessionContext) SnapshotGroupCompact(bufferSize int) (GroupCompactSnapshot, bool) {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	if bufferSize <= 0 || len(s.groupCompactBuffer) < bufferSize {
		return GroupCompactSnapshot{}, false
	}

	eligibleCount := 0
	for _, item := range s.groupCompactBuffer {
		if item.staged {
			break
		}
		eligibleCount++
	}

	if eligibleCount < bufferSize {
		return GroupCompactSnapshot{}, false
	}

	msgs := make([]GroupCompactMessage, eligibleCount)
	msgIDs := make([]string, eligibleCount)
	for i := 0; i < eligibleCount; i++ {
		msgs[i] = s.groupCompactBuffer[i].message
		msgIDs[i] = s.groupCompactBuffer[i].message.MessageID
	}
	return GroupCompactSnapshot{
		Summary:         s.groupCompactSummary,
		Messages:        msgs,
		MessageIDs:      msgIDs,
		ThroughSequence: s.groupCompactBuffer[eligibleCount-1].sequence,
		Generation:      s.groupCompactGeneration,
	}, true
}

// CommitGroupCompact replaces the running summary and removes only raw
// messages included in snapshot. It rejects results invalidated by deletion.
func (s *SessionContext) CommitGroupCompact(snapshot GroupCompactSnapshot, summary string) bool {
	committed, _ := s.CommitGroupCompactWithPersistence(snapshot, summary, nil)
	return committed
}

// CommitGroupCompactWithPersistence keeps a SQL summary durable before it is
// visible to readers or removed from the raw-message buffer.
func (s *SessionContext) CommitGroupCompactWithPersistence(
	snapshot GroupCompactSnapshot, summary string, persist func() (bool, error),
) (bool, error) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return false, nil
	}

	s.mu.Lock()
	defer s.unlockCheckpoint()
	if snapshot.Generation != s.groupCompactGeneration {
		return false, nil
	}
	if persist != nil {
		applied, err := persist()
		if err != nil || !applied {
			return false, err
		}
	}

	// Stash previous active state for potential rollback upon subsequent ban.
	// A retained source batch has no active summary to roll back to.
	s.prevGroupCompactSummary = s.groupCompactSummary
	if s.groupCompactSummary == "" {
		s.prevGroupSummaryGroups = nil
	} else {
		s.prevGroupSummaryGroups = s.groupSummaryGroups
	}

	senderIDs := make([]string, 0, len(snapshot.Messages))
	for _, m := range snapshot.Messages {
		if m.SenderID != "" {
			senderIDs = append(senderIDs, m.SenderID)
		}
	}
	s.lastCommittedMessageIDs = snapshot.MessageIDs
	s.lastCommittedSenderIDs = senderIDs

	if s.validCommittedSources == nil {
		s.validCommittedSources = make(map[uint64]committedSourceInfo)
	}
	s.validCommittedSources[snapshot.ThroughSequence] = committedSourceInfo{
		sequence:   snapshot.ThroughSequence,
		messageIDs: append([]string(nil), snapshot.MessageIDs...),
		senderIDs:  append([]string(nil), senderIDs...),
	}
	if len(s.validCommittedSources) > 32 {
		var seqs []uint64
		for seq := range s.validCommittedSources {
			seqs = append(seqs, seq)
		}
		slices.Sort(seqs)
		for i := 0; i < len(seqs)-32; i++ {
			delete(s.validCommittedSources, seqs[i])
		}
	}

	s.groupCompactSummary = summary

	var firstID, lastID string
	if len(snapshot.MessageIDs) > 0 {
		firstID = snapshot.MessageIDs[0]
		lastID = snapshot.MessageIDs[len(snapshot.MessageIDs)-1]
	}
	formattedMsgs := make([]string, len(snapshot.Messages))
	for i, m := range snapshot.Messages {
		formattedMsgs[i] = m.FormatDisplay()
	}
	// Keep one bounded mapping for the latest compact batch. The summary is the
	// cumulative running summary after this batch, so callers must not present
	// this mapping as the complete set of all historical source messages.
	s.groupSummaryGroups = []SummaryGroup{
		{
			Summary:        summary,
			MessageIDs:     snapshot.MessageIDs,
			StartMessageID: firstID,
			EndMessageID:   lastID,
			Messages:       formattedMsgs,
			StructuredMsgs: snapshot.Messages,
		},
	}

	firstNew := 0
	for firstNew < len(s.groupCompactBuffer) &&
		s.groupCompactBuffer[firstNew].sequence <= snapshot.ThroughSequence {
		firstNew++
	}
	if firstNew > 0 {
		remaining := append([]groupCompactItem(nil), s.groupCompactBuffer[firstNew:]...)
		s.groupCompactBuffer = remaining
	}
	s.UpdatedAt = time.Now()
	return true, nil
}

// GroupRunningSummary returns the latest completed group summary.
func (s *SessionContext) GroupRunningSummary() string {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.groupCompactSummary
}

// SummaryGroups returns a copy of the current summary groups mappings.
func (s *SessionContext) SummaryGroups() []SummaryGroup {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return cloneSummaryGroups(s.groupSummaryGroups)
}

// SetGroupRunningSummary sets the running summary for this session under the lock.
func (s *SessionContext) SetGroupRunningSummary(summary string) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	s.groupCompactSummary = summary
}

// ResetGroupCompact clears summary state and invalidates any in-flight result.
func (s *SessionContext) ResetGroupCompact() {
	if s == nil {
		return
	}
	s.mu.Lock()
	var barriersToWait []*groupDistillationBarrier
	for id, b := range s.groupDistillBarriers {
		barriersToWait = append(barriersToWait, b)
		delete(s.groupDistillBarriers, id)
	}

	s.groupCompactGeneration++
	s.groupCompactSummary = ""
	s.groupCompactBuffer = nil
	s.groupSummaryGroups = nil
	s.prevGroupCompactSummary = ""
	s.prevGroupSummaryGroups = nil
	s.lastCommittedMessageIDs = nil
	s.lastCommittedSenderIDs = nil
	s.validCommittedSources = nil
	s.revokedMessageIDs = nil
	s.UpdatedAt = time.Now()
	s.unlockCheckpoint()

	for _, b := range barriersToWait {
		b.AbortAndWait()
	}
}

// GroupCompactGeneration returns the current compact generation epoch.
func (s *SessionContext) GroupCompactGeneration() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return s.groupCompactGeneration
}

// GroupCompactReady reports whether another full raw-message batch is ready.
// Only committed (unstaged) messages count toward compaction readiness.
func (s *SessionContext) GroupCompactReady(bufferSize int) bool {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if bufferSize <= 0 {
		return false
	}
	eligibleCount := 0
	for _, item := range s.groupCompactBuffer {
		if item.staged {
			break
		}
		eligibleCount++
	}
	return eligibleCount >= bufferSize
}

// GroupCompactBufferCount returns the number of raw messages currently buffered.
func (s *SessionContext) GroupCompactBufferCount() int {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return len(s.groupCompactBuffer)
}

// GroupCompactBufferMessages returns a copy of all buffered group compact messages.
func (s *SessionContext) GroupCompactBufferMessages() []GroupCompactMessage {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.unlockCheckpoint()
	res := make([]GroupCompactMessage, len(s.groupCompactBuffer))
	for i, item := range s.groupCompactBuffer {
		res[i] = item.message
	}
	return res
}

// PendingExtractionBatch wraps an asynchronous memory extraction batch with its originating session and generation epoch.
type PendingExtractionBatch struct {
	Session *SessionContext
	Epoch   uint64
	Items   []memory.PendingExtractionItem
}

// EnqueuePendingTurn appends one completed user/assistant turn. Once the
// per-session random threshold is reached, it atomically returns and clears the
// pending batch for asynchronous extraction.
func (s *SessionContext) EnqueuePendingTurn(
	items []memory.PendingExtractionItem,
	minTurns int,
	maxTurns int,
) (PendingExtractionBatch, bool) {
	if len(items) == 0 {
		return PendingExtractionBatch{}, false
	}
	if minTurns <= 0 {
		minTurns = 3
	}
	if maxTurns < minTurns {
		maxTurns = minTurns
	}

	s.mu.Lock()
	defer s.unlockCheckpoint()

	if s.extractionThreshold < minTurns || s.extractionThreshold > maxTurns {
		s.extractionThreshold = minTurns
		if width := maxTurns - minTurns + 1; width > 1 {
			s.extractionThreshold += rand.IntN(width)
		}
	}
	turn := append([]memory.PendingExtractionItem(nil), items...)
	s.pendingTurns = append(s.pendingTurns, turn)
	s.UpdatedAt = time.Now()
	if len(s.pendingTurns) < s.extractionThreshold {
		return PendingExtractionBatch{}, false
	}

	count := 0
	for _, pendingTurn := range s.pendingTurns {
		count += len(pendingTurn)
	}
	batch := make([]memory.PendingExtractionItem, 0, count)
	for _, pendingTurn := range s.pendingTurns {
		batch = append(batch, pendingTurn...)
	}
	s.pendingTurns = nil
	s.extractionThreshold = 0
	if s.epoch == 0 {
		s.epoch = 1
	}
	return PendingExtractionBatch{
		Session: s,
		Epoch:   s.epoch,
		Items:   batch,
	}, true
}

func (s *SessionContext) PendingTurnCount() int {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	return len(s.pendingTurns)
}

// minHistory 是历史消息数的下限，防止配置过小导致对话无法进行。
const minHistory = 4

// SessionManager 管理多个会话上下文，支持多用户/多群聊隔离
type SessionManager struct {
	Checkpoints *sessionstate.Store
	*runtimescope.Scope
	sessions          map[string]*SessionContext
	pendingOutbound   map[string]*pendingOutboundSession
	cold              map[string]time.Time
	groupNames        map[string]string
	mu                sync.RWMutex
	groupSummaryStore *groupsummary.Store
	MaxHistory        int           // 单个会话保留的最大历史消息数
	TTL               time.Duration // 会话有效期
}

// NewSessionManager 创建新的会话管理器
func NewSessionManager(scopes ...*runtimescope.Scope) *SessionManager {
	sm := NewInactiveSessionManager(runtimescope.First(scopes))
	sm.Go(sm.RunCleanup)
	return sm
}

// NewInactiveSessionManager permits checkpoint restoration and generation
// transfer before the runtime admits its cleanup worker.
func NewInactiveSessionManager(scope *runtimescope.Scope) *SessionManager {
	sm := &SessionManager{
		Scope:           scope,
		sessions:        make(map[string]*SessionContext),
		pendingOutbound: make(map[string]*pendingOutboundSession),
		cold:            make(map[string]time.Time),
		groupNames:      make(map[string]string),
		MaxHistory:      50,
		TTL:             24 * time.Hour,
	}
	// MAX_CONTEXT_MESSAGES env 覆盖默认值；运行期再修改 env 会在每次裁剪时生效
	// （见 agent.go effectiveMaxHistory）。
	if v := scope.Getenv("MAX_CONTEXT_MESSAGES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= minHistory && (scope == nil || scope.Config == nil || !scope.Config.IsDatabase()) {
			sm.MaxHistory = n
		}
	}
	// SQL scopes read the current limit on every trim; retain the code fallback
	// here so deleting an override does not keep the startup value indefinitely.
	return sm
}

// SetGroupSummaryStore enables lazy restoration when a group session is born.
func (sm *SessionManager) SetGroupSummaryStore(store *groupsummary.Store) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.groupSummaryStore = store
}

// TransferSessionsTo keeps live conversation state when an instance runtime is
// rebuilt after a database setting change. The old runtime must be stopped first.
func (sm *SessionManager) TransferSessionsTo(next *SessionManager) {
	if sm == nil || next == nil || sm == next {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	next.mu.Lock()
	defer next.mu.Unlock()
	if sm.Checkpoints != nil {
		next.Checkpoints = sm.Checkpoints
	}
	for id, session := range sm.sessions {
		session.SetScope(next.Scope)
		session.mu.Lock()
		session.checkpoints = next.Checkpoints
		delete(next.cold, id)
		session.mu.Unlock()
		next.sessions[id] = session
	}
	for id, name := range sm.groupNames {
		next.groupNames[id] = name
	}
	for id, updated := range sm.cold {
		if _, live := next.sessions[id]; !live {
			next.cold[id] = updated
		}
	}
	sm.cold = make(map[string]time.Time)
	sm.sessions = make(map[string]*SessionContext)
	sm.groupNames = make(map[string]string)
}

// GetOrCreate 获取或创建会话，支持跨适配器别名解析（例如 onebot:group:xxx ↔ group:xxx）。
func (sm *SessionManager) GetOrCreate(sessionID string) *SessionContext {
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	aliases := memory.SessionKeyAliases(sessionID)

	sm.mu.RLock()
	if session, exists := sm.sessions[canonicalID]; exists {
		sm.mu.RUnlock()
		return session
	}
	if session, exists := sm.sessions[sessionID]; exists {
		sm.mu.RUnlock()
		return session
	}
	for _, alias := range aliases {
		if session, exists := sm.sessions[alias]; exists {
			sm.mu.RUnlock()
			return session
		}
	}
	sm.mu.RUnlock()

	sm.mu.Lock()
	defer sm.mu.Unlock()
	if session, ok := sm.restoreColdLocked(canonicalID); ok {
		return session
	}
	// 双重检查
	if session, exists := sm.sessions[canonicalID]; exists {
		return session
	}
	if session, exists := sm.sessions[sessionID]; exists {
		delete(sm.sessions, sessionID)
		sm.sessions[canonicalID] = session
		return session
	}
	for _, alias := range aliases {
		if session, exists := sm.sessions[alias]; exists {
			delete(sm.sessions, alias)
			sm.sessions[canonicalID] = session
			return session
		}
	}

	if pending := sm.pendingOutbound[canonicalID]; pending != nil {
		sm.publishSessionLocked(canonicalID, pending.session)
		return pending.session
	}
	session := sm.newSessionLocked(sessionID, canonicalID)
	sm.publishSessionLocked(canonicalID, session)
	return session
}

func (sm *SessionManager) newSessionLocked(sessionID, canonicalID string) *SessionContext {
	summary := ""
	s := strings.ToLower(canonicalID)
	isGroupSession := strings.HasPrefix(s, "group:") || strings.Contains(s, ":group:")
	if sm.groupSummaryStore != nil && isGroupSession && (sm.Checkpoints == nil || sm.Checkpoints.Revision(canonicalID) == 0) {
		record, ok, err := sm.groupSummaryStore.Get(canonicalID)
		if err != nil {
			sm.Log().Warn(logs.SYSTEM, "恢复群聊总结失败 ("+canonicalID+"): "+err.Error())
		} else if ok {
			summary = record.Summary
		}
	}
	gName := sm.groupNames[canonicalID]
	if gName == "" {
		gName = sm.groupNames[sessionID]
	}
	return &SessionContext{
		ConversationID:      sessionID,
		History:             make([]ChatMessage, 0),
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
		epoch:               1,
		groupCompactSummary: summary,
		scope:               sm.Scope,
		groupName:           gName,
	}
}

func (sm *SessionManager) publishSessionLocked(canonicalID string, session *SessionContext) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.checkpoints = sm.Checkpoints
	if sm.Checkpoints != nil {
		session.checkpointRevision = sm.Checkpoints.Revision(canonicalID)
	}
	if data, err := json.Marshal(session.checkpointLocked()); err == nil {
		session.checkpointHash = sha256.Sum256(data)
	}
	delete(sm.pendingOutbound, canonicalID)
	sm.sessions[canonicalID] = session
}

type pendingOutboundSession struct {
	session *SessionContext
	users   int
}

// ReserveOutboundSession shares the destination's reset epoch across sends and
// inbound turns. A new destination stays outside the session store until a
// confirmed delivery or regular GetOrCreate. Call release when delivery ends
// and confirm under the session's WithEpochCommit after an ACK.
func (sm *SessionManager) ReserveOutboundSession(sessionID string) (session *SessionContext, confirm func() bool, release func()) {
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if session, ok := sm.getLocked(sessionID, canonicalID); ok {
		return session, func() bool { return true }, func() {}
	}
	pending := sm.pendingOutbound[canonicalID]
	if pending == nil {
		pending = &pendingOutboundSession{session: sm.newSessionLocked(sessionID, canonicalID)}
		sm.pendingOutbound[canonicalID] = pending
	}
	pending.users++
	confirm = func() bool {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		if sm.pendingOutbound[canonicalID] == pending {
			sm.publishSessionLocked(canonicalID, pending.session)
		}
		return sm.sessions[canonicalID] == pending.session
	}
	release = func() {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		pending.users--
		if pending.users == 0 && sm.pendingOutbound[canonicalID] == pending {
			delete(sm.pendingOutbound, canonicalID)
		}
	}
	return pending.session, confirm, release
}

// SetGroupName records or updates the cached human-readable group name for a session.
func (sm *SessionManager) SetGroupName(sessionID, name string) {
	name = strings.TrimSpace(name)
	if sm == nil || name == "" {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.groupNames == nil {
		sm.groupNames = make(map[string]string)
	}
	sm.groupNames[canonicalID] = name
	sm.groupNames[sessionID] = name
	if s, exists := sm.sessions[canonicalID]; exists {
		s.SetGroupName(name)
	} else if s, exists := sm.sessions[sessionID]; exists {
		s.SetGroupName(name)
	} else if pending := sm.pendingOutbound[canonicalID]; pending != nil {
		pending.session.SetGroupName(name)
	}
}

// GetGroupName returns the cached group name for a session, if known.
func (sm *SessionManager) GetGroupName(sessionID string) string {
	if sm == nil {
		return ""
	}
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if name, ok := sm.groupNames[canonicalID]; ok && name != "" {
		return name
	}
	if name, ok := sm.groupNames[sessionID]; ok && name != "" {
		return name
	}
	for _, alias := range memory.SessionKeyAliases(sessionID) {
		if name, ok := sm.groupNames[alias]; ok && name != "" {
			return name
		}
	}
	if s, exists := sm.sessions[canonicalID]; exists {
		return s.GroupName()
	}
	if s, exists := sm.sessions[sessionID]; exists {
		return s.GroupName()
	}
	return ""
}

// RunCleanup 定时清理过期会话，直到所属 Scope 取消。
func (sm *SessionManager) RunCleanup() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-sm.Context().Done():
			return
		case <-ticker.C:
		}
		sm.Cleanup()
	}
}

// Cleanup 清理超过 TTL 未更新的会话
func (sm *SessionManager) Cleanup() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	now := time.Now()
	for id, s := range sm.sessions {
		s.mu.Lock()
		expired := now.Sub(s.UpdatedAt) > sm.TTL && s.activeCancel == nil && !s.hasLiveSequencesLocked()
		if expired {
			s.subagentEpochRetired = true
			s.cancelSubagentEpochLocked()
		}
		updatedAt := s.UpdatedAt
		s.unlockCheckpoint()
		if expired {
			if sm.Checkpoints != nil && !s.IsMock() && sm.Checkpoints.Revision(id) > 0 {
				sm.cold[id] = updatedAt
			}
			delete(sm.sessions, id)
		}
	}
}

// ── core.Session interface implementation ──

// ID 返回会话的唯一标识符
func (s *SessionContext) ID() string {
	return s.ConversationID
}

// AddMessage 添加一条 core.ChatMessage 到会话历史
func (s *SessionContext) AddMessage(msg core.ChatMessage) {
	s.AddMessageTracked(msg)
}

// AddMessageTracked returns an exact history handle for transient public output.
func (s *SessionContext) AddMessageTracked(msg core.ChatMessage) uint64 {
	return s.AddMessageAtEpoch(msg, 0)
}

// AddMessageAtEpoch records confirmed delivery without reviving reset history.
func (s *SessionContext) AddMessageAtEpoch(msg core.ChatMessage, epoch uint64) uint64 {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if epoch != 0 && s.epoch != epoch {
		return 0
	}
	return s.addMessageLocked(msg)
}

func (s *SessionContext) addMessageLocked(msg core.ChatMessage) uint64 {
	if s.RecoveryError() != nil {
		return 0
	}
	// 转换 core.ChatMessage -> llm.ChatMessage
	llmMsg := ChatMessage{
		Role:          string(msg.Role),
		Content:       msg.Content,
		ToolCallID:    msg.ToolCallID,
		ProviderState: msg.ProviderState,
	}
	if isPrivateConversation(s.ConversationID) {
		llmMsg.RecordedAt = time.Now().Round(0)
	}
	if len(msg.ToolCalls) > 0 {
		llmMsg.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
		for j, tc := range msg.ToolCalls {
			llmMsg.ToolCalls[j] = ToolCall{
				ID:   tc.ID,
				Type: tc.Type,
				Function: ToolCallFunction{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			}
		}
	}
	if len(s.historySeq) != len(s.History) {
		s.historySeq = make([]uint64, len(s.History))
		for i := range s.History {
			s.nextMsgSeq++
			s.historySeq[i] = s.nextMsgSeq
		}
	}
	s.nextMsgSeq++
	s.historySeq = append(s.historySeq, s.nextMsgSeq)
	s.History = append(s.History, llmMsg)
	s.UpdatedAt = time.Now()
	return s.nextMsgSeq
}

// Messages 以 core.ChatMessage 切片形式返回会话历史
func (s *SessionContext) Messages() []core.ChatMessage {
	s.mu.Lock() // 用写锁，因为 convertToCoreMessages 会读取整个切片
	defer s.unlockCheckpoint()

	return convertToCoreMessages(s.History)
}

// Clear 清空当前会话的所有消息
func (s *SessionContext) Clear() {
	s.mu.Lock()
	defer s.unlockCheckpoint()

	s.History = nil
	s.activeSkills = nil
	s.historySeq = nil
	s.privateCompact = nil
	s.privateCompactReserved = false
	s.privateCompacting = false
	s.privateCompactID++
	s.groupCompactSummary = ""
	s.groupCompactBuffer = nil
	s.groupSummaryGroups = nil
	s.groupCompactGeneration++
	s.pendingTurns = nil
	s.extractionThreshold = 0
	s.deliveryFailure = nil
	s.botLoopTurns = nil
	s.botLoopConfig = ""
	s.botLoopTail = nil
	s.botLoopEpoch++
	s.lastSystemPrompt = ""
	s.lastActualRequest = nil
	s.lastRequestAt = time.Time{}
	s.lastModelName = ""
	s.lastUserPrompt = ""
	s.UpdatedAt = time.Now()
}

// ResetGroupCompact clears one active group's compact state without deleting
// its normal conversation history.
func (sm *SessionManager) ResetGroupCompact(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	aliases := memory.SessionKeyAliases(sessionID)
	_, _ = sm.Get(canonicalID)

	sm.mu.RLock()
	session, ok := sm.sessions[canonicalID]
	if !ok {
		session, ok = sm.sessions[sessionID]
	}
	if !ok {
		for _, alias := range aliases {
			if s, found := sm.sessions[alias]; found {
				session = s
				ok = true
				break
			}
		}
	}
	if !ok {
		if pending := sm.pendingOutbound[canonicalID]; pending != nil {
			session, ok = pending.session, true
		}
	}
	sm.mu.RUnlock()
	if !ok {
		return false
	}
	session.ResetGroupCompact()
	return true
}

// ResetSession resets the specified session across canonical keys and aliases,
// cancelling active generation, clearing history/buffers/summaries, and removing
// persisted group summary from disk.
func (sm *SessionManager) ResetSession(sessionID string) error {
	return sm.ResetSessionWithOptions(sessionID, ResetOptions{})
}

// ResetSessionWithOptions resets the specified session across canonical keys
// and aliases using the supplied reset options.
func (sm *SessionManager) ResetSessionWithOptions(sessionID string, options ResetOptions) error {
	if sm == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	aliases := memory.SessionKeyAliases(sessionID)
	if session, ok := sm.Get(canonicalID); ok {
		if err := session.(*SessionContext).RecoveryError(); err != nil {
			return fmt.Errorf("%w: %w", ErrSessionRecovery, err)
		}
	}

	sm.mu.RLock()
	session, ok := sm.sessions[canonicalID]
	if !ok {
		session, ok = sm.sessions[sessionID]
	}
	if !ok {
		for _, alias := range aliases {
			if s, found := sm.sessions[alias]; found {
				session = s
				ok = true
				break
			}
		}
	}
	if !ok {
		if pending := sm.pendingOutbound[canonicalID]; pending != nil {
			session, ok = pending.session, true
		}
	}
	store := sm.groupSummaryStore
	sm.mu.RUnlock()

	if ok && session != nil {
		return session.ResetSessionWithOptions(store, options)
	} else if store != nil {
		return store.Delete(canonicalID)
	}
	return nil
}

// ── core.SessionStore interface implementation ──

// Get 获取指定会话，返回 core.Session 接口
func (sm *SessionManager) Get(sessionID string) (core.Session, bool) {
	sessionID = strings.TrimSpace(sessionID)
	canonicalID := memory.CanonicalSessionKey(sessionID)
	if canonicalID == "" {
		canonicalID = sessionID
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	session, ok := sm.getLocked(sessionID, canonicalID)
	if !ok {
		return nil, false
	}
	return session, true
}

func (sm *SessionManager) getLocked(sessionID, canonicalID string) (*SessionContext, bool) {
	if s, ok := sm.sessions[canonicalID]; ok {
		return s, true
	}
	if s, ok := sm.sessions[sessionID]; ok {
		return s, true
	}
	for _, alias := range memory.SessionKeyAliases(sessionID) {
		if s, ok := sm.sessions[alias]; ok {
			return s, true
		}
	}
	if session, ok := sm.restoreColdLocked(canonicalID); ok {
		return session, true
	}
	return nil, false
}

// Create 创建一个新的会话并返回 core.Session 接口
func (sm *SessionManager) Create(sessionID string) core.Session {
	return sm.GetOrCreate(sessionID)
}

// Delete 删除指定会话
func (sm *SessionManager) Delete(sessionID string) {
	canonicalID := memory.CanonicalSessionKey(strings.TrimSpace(sessionID))
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if pending := sm.pendingOutbound[canonicalID]; pending != nil {
		pending.session.mu.Lock()
		pending.session.epoch++
		pending.session.mu.Unlock()
		delete(sm.pendingOutbound, canonicalID)
	}
	session, ok := sm.sessions[canonicalID]
	if !ok {
		session, ok = sm.restoreColdLocked(canonicalID)
	}
	if ok && session.RecoveryError() != nil {
		// The ID must remain recoverable if neither copy can currently be read.
		return
	}
	if ok {
		session.mu.Lock()
		session.subagentEpochRetired = true
		session.cancelSubagentEpochLocked()
		session.cancelSequencesLocked()
		if session.activeCancel != nil {
			session.activeCancel()
			session.activeCancel = nil
		}
		session.checkpointDeleted = true
		session.unlockCheckpoint()
	}
	keys := append(memory.SessionKeyAliases(sessionID), canonicalID, sessionID)
	for _, key := range keys {
		delete(sm.sessions, key)
		delete(sm.cold, key)
	}
}

// Count returns the number of active sessions.
func (sm *SessionManager) Count() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.sessions)
}

// ListSessions returns a paginated slice of session contexts.
// CountVisible returns the number of live sessions that are not Direct Chat (mock)
// sessions. It only reads the trusted atomic flag, without sorting or locking
// individual sessions, so it is cheap enough for the overview poll.
func (sm *SessionManager) CountVisible() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	n := 0
	for _, sess := range sm.sessions {
		if !sess.IsMock() {
			n++
		}
	}
	return n
}

// MockSessionIDs snapshots the trusted identities of live Direct Chat sessions.
// It does not load cold checkpoints or lock/read individual message histories.
func (sm *SessionManager) MockSessionIDs() []string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var ids []string
	for _, session := range sm.sessions {
		if session.IsMock() {
			ids = append(ids, session.ID())
		}
	}
	return ids
}

func (sm *SessionManager) ListSessions(offset, limit int) []*SessionContext {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = len(sm.sessions) + len(sm.cold)
	}

	type sessionEntry struct {
		context   *SessionContext
		id        string
		updatedAt time.Time
	}

	entries := make([]sessionEntry, 0, len(sm.sessions))
	for _, session := range sm.sessions {
		session.mu.Lock()
		entries = append(entries, sessionEntry{
			context:   session,
			id:        session.ConversationID,
			updatedAt: session.UpdatedAt,
		})
		session.mu.Unlock()
	}
	for id, updated := range sm.cold {
		record, err := sm.Checkpoints.Read(id)
		if err != nil {
			continue
		}
		session, err := sm.restoreCheckpoint(record)
		if err == nil {
			entries = append(entries, sessionEntry{context: session, id: session.ConversationID, updatedAt: updated})
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].updatedAt.Equal(entries[j].updatedAt) {
			return entries[i].id < entries[j].id
		}
		return entries[i].updatedAt.After(entries[j].updatedAt)
	})

	if offset >= len(entries) {
		return nil
	}

	end := min(offset+limit, len(entries))

	result := make([]*SessionContext, 0, end-offset)
	for _, entry := range entries[offset:end] {
		result = append(result, entry.context)
	}
	return result
}

// MessageTimeLayout is the date-qualified layout for message timestamps shown
// to the model and the web console. Older persisted records may still carry
// only the clock part ("15:04:05").
const MessageTimeLayout = "2006-01-02 15:04:05"

// FormatMessageTime renders a message timestamp in the server's local zone.
func FormatMessageTime(t time.Time) string {
	return t.Format(MessageTimeLayout)
}
