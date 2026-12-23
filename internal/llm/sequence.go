package llm

import (
	"context"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"sync"
	"time"
)

const (
	interruptHoldThreshold = 3
	interruptHoldWindow    = 10 * time.Second
)

// NOTE: 后续插件系统完善后，这个连续打断退避与消息合并功能必须从 agent loop
// 的硬编码逻辑迁移为 core 插件；届时这里只保留通用的执行序列和取消语义。

// executionSequence owns private, in-memory task state. Conversation history,
// memory ownership and the sandbox namespace remain on the parent session.
type executionSequence struct {
	mu              sync.Mutex
	completionOnly  bool // Can be reclaimed when idle; never held dialogue state.
	tail            *SessionTurn
	active          *SessionTurn
	transcript      []ChatMessage
	transcriptTurns []sequenceTranscriptTurn
	billing         *BillingRunState
	skills          *SessionContext
	proactive       bool
	messageIDs      map[uint64]bool
	memoryWritten   bool
	skillInputs     []string
	// interruptStreak and holdUntil implement the temporary hard-coded burst
	// protection for in-flight dialogue endpoint calls.
	interruptStreak int
	holdUntil       time.Time
	// Probes are messages accepted during a hold. They validate concurrently,
	// commit in arrival order, and only then replace the current held owner.
	probeQueue   []*SessionTurn
	probeChanged chan struct{}
	holdGate     chan struct{}
	// Per-input transient metadata waiting for the next successful model call.
	batchInputs      []dialogueBatchInput
	checkpointInputs []dialogueCheckpointInput
}

// ReserveSequenceTurn reserves arrival order without serializing other senders.
// Only explicit injection triggers cancel earlier work in the same lane.
func (s *SessionContext) ReserveSequenceTurn(key string, interrupt, proactive bool) *SessionTurn {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if s.epoch == 0 {
		s.epoch = 1
	}
	return s.reserveSequenceTurnLocked(context.Background(), key, interrupt, proactive, false)
}

// ReserveSubagentCompletionTurn queues a wake-up in the sender's lane without
// interrupting ordinary turns, and is itself protected from ordinary wakes.
// A stale epoch cannot reserve authority; reset still cancels existing turns.
// Delivery workers use WaitForCompletion to abandon a revoked reservation.
func (s *SessionContext) ReserveSubagentCompletionTurn(ctx context.Context, key string, epoch uint64) *SessionTurn {
	if s == nil || ctx.Err() != nil || key == "" || epoch == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch || s.subagentEpochRetired || s.RecoveryError() != nil {
		return nil
	}
	return s.reserveSequenceTurnLocked(ctx, key, false, false, true)
}

func (s *SessionContext) reserveSequenceTurnLocked(parent context.Context, key string, interrupt, proactive, completion bool) *SessionTurn {
	if s.sequences == nil {
		s.sequences = make(map[string]*executionSequence)
	}
	lane := s.sequences[key]
	if lane == nil {
		lane = &executionSequence{skills: &SessionContext{epoch: s.epoch}, proactive: proactive, messageIDs: make(map[uint64]bool), completionOnly: completion}
		s.sequences[key] = lane
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	t := &SessionTurn{done: make(chan struct{}), epoch: s.epoch, lane: lane, ctx: ctx, session: s}
	now := time.Now()
	ordinary := !proactive && !completion
	holdActive := !lane.holdUntil.IsZero() && (now.Before(lane.holdUntil) || len(lane.probeQueue) > 0)
	if !holdActive {
		lane.holdUntil = time.Time{}
	}
	interruptedCall := interrupt && !completion && lane.active != nil &&
		!lane.active.completion && lane.active.modelInFlight.Load() && !lane.active.Interrupted()
	if ordinary {
		if holdActive {
			// A new message restarts the quiet window. It validates as a probe
			// without waiting behind the held owner, so an early rejection
			// leaves the previously valid owner to run when the window ends.
			lane.holdUntil = now.Add(interruptHoldWindow)
		} else if interruptedCall {
			lane.interruptStreak++
			if lane.interruptStreak >= interruptHoldThreshold {
				lane.interruptStreak = 0
				lane.holdUntil = now.Add(interruptHoldWindow)
				lane.holdGate = make(chan struct{})
				t.gate = lane.holdGate
			}
		}
	}
	if completion {
		t.completion, t.completionKey = true, key
		t.skillState = &SessionContext{epoch: s.epoch}
	} else {
		lane.completionOnly = false
	}
	t.cancel = func() { t.authorityMu.Lock(); defer t.authorityMu.Unlock(); cancel() }
	if s.RecoveryError() != nil {
		t.cancel()
	}
	if ordinary && holdActive {
		if lane.holdGate == nil {
			lane.holdGate = make(chan struct{})
			if lane.active != nil && lane.active.gate == nil {
				lane.active.gate = lane.holdGate
			}
		}
		t.probeGate = lane.holdGate
		t.gate = make(chan struct{})
		lane.holdGate = t.gate
		t.batchProbe = true
		lane.probeQueue = append(lane.probeQueue, t)
		lane.signalProbeChangeLocked()
		return t
	}
	if lane.tail != nil {
		t.wait = lane.tail.done
		lane.tail.next = t
	}
	if interrupt {
		if lane.active != nil {
			lane.active.cancel()
		}
		// Pending dialogue turns still prepare and retain their inputs, but
		// never call the model. A completion is independent of an injection.
		for old := lane.tail; old != nil; old = old.previous {
			if !old.completion {
				old.cancel()
			}
		}
	}
	t.previous = lane.tail
	lane.tail = t
	return t
}

func (lane *executionSequence) signalProbeChangeLocked() {
	if lane.probeChanged != nil {
		close(lane.probeChanged)
	}
	lane.probeChanged = make(chan struct{})
}

func (lane *executionSequence) removeProbeLocked(t *SessionTurn) {
	for i, probe := range lane.probeQueue {
		if probe != t {
			continue
		}
		copy(lane.probeQueue[i:], lane.probeQueue[i+1:])
		lane.probeQueue[len(lane.probeQueue)-1] = nil
		lane.probeQueue = lane.probeQueue[:len(lane.probeQueue)-1]
		if len(lane.probeQueue) == 0 {
			lane.probeQueue = nil
		}
		lane.signalProbeChangeLocked()
		return
	}
}

func (lane *executionSequence) openGateLocked(t *SessionTurn) {
	if t == nil || t.gate == nil || t.gateClosed {
		return
	}
	close(t.gate)
	t.gateClosed = true
}

// promoteProbeLocked commits a probe in arrival order. Older prepared turns
// stay alive as the fallback owner until this probe is actually accepted.
func (s *SessionContext) promoteProbeLocked(t *SessionTurn, lane *executionSequence) bool {
	if !t.batchProbe || t.Interrupted() || len(lane.probeQueue) == 0 || lane.probeQueue[0] != t {
		return false
	}
	t.batchPredecessor = lane.active
	if lane.tail != nil {
		t.wait = lane.tail.done
		lane.tail.next = t
	}
	t.previous = lane.tail
	lane.tail = t
	lane.completionOnly = false
	t.batchProbe = false
	t.batchStaged = true
	return true
}

// waitForEndpointHold delays only the turn that would issue the next model
// request. Cancellation wakes queued predecessors immediately so their user
// inputs can be committed to history before the eventual batch call.
func (t *SessionTurn) waitForEndpointHold(ctx context.Context) bool {
	if t == nil || t.lane == nil || t.completion {
		return true
	}
	lane := t.lane
	if !t.waitPriorCompletions(ctx) {
		return false
	}
	lane.mu.Lock()
	if t.batchStaged && !t.batchAccepted {
		for old := t.previous; old != nil; old = old.previous {
			if !old.completion {
				old.cancel()
			}
		}
		t.batchAccepted = true
		t.batchStaged = false
	}
	lane.openGateLocked(t)
	lane.removeProbeLocked(t)
	lane.mu.Unlock()
	for {
		lane.mu.Lock()
		deadline := lane.holdUntil
		pendingProbes := len(lane.probeQueue) > 0
		probeChanged := lane.probeChanged
		if probeChanged == nil {
			probeChanged = make(chan struct{})
			lane.probeChanged = probeChanged
		}
		lane.mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if pendingProbes {
			select {
			case <-ctx.Done():
				return false
			case <-probeChanged:
				continue
			}
		}
		if deadline.IsZero() {
			return true
		}
		now := time.Now()
		if !now.Before(deadline) {
			lane.mu.Lock()
			if !lane.holdUntil.Equal(deadline) || len(lane.probeQueue) > 0 {
				lane.mu.Unlock()
				continue
			}
			if time.Now().Before(deadline) {
				lane.mu.Unlock()
				continue
			}
			lane.holdUntil = time.Time{}
			lane.mu.Unlock()
			return true
		}
		timer := time.NewTimer(deadline.Sub(now))
		select {
		case <-ctx.Done():
			stopTimer(timer)
			return false
		case <-timer.C:
		}
	}
}

// waitPriorCompletions waits only for protected completion turns reserved
// ahead of this candidate, not for the fallback owner it may replace.
func (t *SessionTurn) waitPriorCompletions(ctx context.Context) bool {
	for {
		lane := t.lane
		lane.mu.Lock()
		var wait <-chan struct{}
		for prior := t.previous; prior != nil; prior = prior.previous {
			if prior.completion {
				wait = prior.done
				break
			}
		}
		lane.mu.Unlock()
		if wait == nil {
			return ctx.Err() == nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return false
		}
	}
}

// openBatchGate allows the next queued input to begin validation once this
// turn has finished its serialized skill-input processing. Execution authority
// still transfers only when waitForEndpointHold accepts the newer candidate.
func (t *SessionTurn) openBatchGate() {
	if t == nil || t.lane == nil {
		return
	}
	lane := t.lane
	lane.mu.Lock()
	lane.openGateLocked(t)
	lane.mu.Unlock()
}

func stopTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

// beginModelCall and endModelCall synchronize in-flight accounting with
// reserveSequenceTurnLocked under the lane mutex. They are called around the
// actual provider.Chat invocation, not around billing or settlement. A
// successful, non-interrupted provider response breaks the interrupt streak.
func (t *SessionTurn) beginModelCall() bool {
	if t == nil || t.lane == nil || t.completion {
		return true
	}
	lane := t.lane
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if t.Interrupted() {
		return false
	}
	t.modelInFlight.Store(true)
	return true
}

func (t *SessionTurn) endModelCall(completed bool) {
	if t == nil || t.lane == nil || t.completion {
		return
	}
	lane := t.lane
	lane.mu.Lock()
	t.modelInFlight.Store(false)
	if completed && !t.Interrupted() {
		lane.interruptStreak = 0
		if t.batchRecorded {
			lane.consumeBatchInputsLocked(t.batchTranscriptIndex)
		}
	}
	lane.mu.Unlock()
}

// WaitForCompletion waits for a reserved completion's FIFO slot or revocation.
// A false return releases the reservation; on true the caller must defer Done.
func (t *SessionTurn) WaitForCompletion() bool {
	if t == nil || !t.completion {
		return false
	}
	if !t.waitSequence(t.ctx.Done()) || t.Interrupted() {
		t.Done()
		return false
	}
	return true
}

func (t *SessionTurn) waitSequence(canceled <-chan struct{}) bool {
	for {
		t.lane.mu.Lock()
		wait := t.wait
		t.lane.mu.Unlock()
		if wait == nil {
			return true
		}
		select {
		case <-canceled:
			return false
		case <-wait:
			// A queued completion can finish out of order. Recheck the link:
			// its successor now waits for the nearest remaining predecessor.
		}
	}
}

// unlinkTurnLocked removes a reservation without waiting or leaving a forwarding
// goroutine behind. Done closes t.done after this to notify existing waiters.
func (lane *executionSequence) unlinkTurnLocked(t *SessionTurn) {
	if t.previous != nil {
		t.previous.next = t.next
	}
	if t.next != nil {
		t.next.previous = t.previous
		t.next.wait = t.wait
	} else {
		lane.tail = t.previous
	}
	t.previous, t.next, t.wait = nil, nil, nil
}

func (t *SessionTurn) Context() context.Context {
	if t != nil && t.ctx != nil {
		return t.ctx
	}
	return context.Background()
}

func (t *SessionTurn) Interrupted() bool {
	return t != nil && t.ctx != nil && t.ctx.Err() != nil
}

// WithAuthority admits a transport operation before revocation. Once admitted,
// it is in flight and may have side effects; never wait for I/O under this lock.
func (t *SessionTurn) WithAuthority(write func() error) error {
	if t == nil || t.ctx == nil {
		return write()
	}
	t.authorityMu.Lock()
	canceled := t.Interrupted()
	t.authorityMu.Unlock()
	if canceled {
		return context.Canceled
	}
	return write()
}

// UnreportedReceipt also covers adapter rejection before PrepareTurnMessages.
// The terminal owner must not discard an inherited billing ledger on early exit.
func (t *SessionTurn) UnreportedReceipt(engine *Engine) string {
	if t == nil || t.lane == nil || t.completion || t.Interrupted() {
		return ""
	}
	t.lane.mu.Lock()
	if t.batchProbe {
		t.lane.mu.Unlock()
		return ""
	}
	state := t.lane.billing
	t.lane.mu.Unlock()
	if state == nil || !state.BillingActive {
		return ""
	}
	ctx, cancel := context.WithCancel(engine.Context())
	defer cancel()
	stop := context.AfterFunc(t.Context(), cancel)
	defer stop()
	if t.Interrupted() {
		return ""
	}
	receipt := engine.UnreportedBillingReceipt(ctx, state)
	if t.Interrupted() {
		return ""
	}
	return receipt
}

// UnreportedBillingReceipt formats the settled usage of state once its pending
// charges finish, or "" when nothing was billed. Runs that own no SessionTurn,
// such as temporary conversations, use it as their early-exit fallback.
func (e *Engine) UnreportedBillingReceipt(ctx context.Context, state *BillingRunState) string {
	if e == nil || state == nil || !state.BillingActive || !e.waitBilling(ctx, state) {
		return ""
	}
	receipt, usage := state.Receipt(), state.Usage()
	if receipt.IterationsBilled == 0 && !receipt.WelcomeGranted && usage.TotalTokens == 0 {
		return ""
	}
	return billing.FormatReceipt(receipt.TotalBilledMinor, usage.PromptTokens, usage.CompletionTokens, receipt.LastBalanceMinor, receipt.WelcomeGranted)
}

func (t *SessionTurn) SkillSession() *SessionContext {
	if t == nil || t.lane == nil {
		return nil
	}
	return t.skillState
}

// PrepareTurnMessages is called after Wait, once the adapter has vetted the input.
// The request's transient background is never copied to the next attempt.
func (s *SessionContext) PrepareTurnMessages(t *SessionTurn, durable, prompt string, billing *BillingRunState) ([]ChatMessage, *BillingRunState, uint64) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if t != nil && (t.epoch != s.epoch || t.completion) {
		return nil, billing, 0
	}
	var lane *executionSequence
	if t != nil && t.lane != nil {
		lane = t.lane
		lane.mu.Lock()
		defer lane.mu.Unlock()
		if t.batchProbe && !s.promoteProbeLocked(t, lane) {
			return nil, billing, 0
		}
	}
	s.UpdatedAt = time.Now()
	if len(s.historySeq) != len(s.History) {
		s.historySeq = make([]uint64, len(s.History))
		for i := range s.History {
			s.nextMsgSeq++
			s.historySeq[i] = s.nextMsgSeq
		}
	}
	history := cloneMessages(s.History)
	for i := range history {
		history[i].RecordedAt = time.Time{}
	}
	s.nextMsgSeq++
	id := s.nextMsgSeq
	var recordedAt time.Time
	if isPrivateConversation(s.ConversationID) {
		recordedAt = s.UpdatedAt.Round(0)
	}
	s.History = append(s.History, ChatMessage{Role: "user", Content: durable, RecordedAt: recordedAt})
	s.historySeq = append(s.historySeq, id)
	if lane == nil {
		return append(history, ChatMessage{Role: "user", Content: prompt}), billing, id
	}
	// The predecessor has finished and no new model request exists yet. Apply
	// late delivery facts before filtering shared history or computing indices.
	lane.applyPendingFinalProgress()
	lane.active = t
	t.skillState = &SessionContext{epoch: s.epoch, activeSkills: lane.skills.skillSnapshot()}
	if lane.proactive {
		t.skillState.activeSkills = nil
		lane.memoryWritten = false
		lane.skillInputs = nil
	}
	lane.skills = t.skillState
	var messages []ChatMessage
	for i, msg := range history {
		if !lane.messageIDs[s.historySeq[i]] {
			messages = append(messages, msg)
		}
	}
	t.transcriptStart = 0
	for _, message := range messages {
		if message.Role != "system" {
			t.transcriptStart++
		}
	}
	if !lane.proactive {
		messages = append(messages, cloneMessages(lane.transcript)...)
	}
	t.batchTranscriptIndex = len(lane.transcript)
	messages = append(messages, ChatMessage{Role: "user", Content: durable})
	t.inputIndex = t.transcriptStart + len(lane.transcript)
	if lane.proactive {
		t.inputIndex = t.transcriptStart
	}
	t.durable = durable
	t.messageSeq = id
	lane.messageIDs[id] = true
	start := len(messages) - len(lane.transcript) - 1
	if lane.proactive {
		start = len(messages) - 1
	}
	lane.transcript = cloneMessages(messages[start:])
	if !lane.proactive {
		lane.transcriptTurns = append(lane.transcriptTurns, sequenceTranscriptTurn{
			inputID: id, inputIndex: len(lane.transcript) - 1, finalIndex: -1,
		})
	}
	messages[len(messages)-1].Content = prompt
	if lane.billing == nil {
		lane.billing = billing
	}
	return messages, lane.billing, id
}

func (t *SessionTurn) saveTranscript(messages []ChatMessage) {
	if t == nil || t.lane == nil || t.completion {
		return
	}
	// System/Skills instructions are rebuilt from live state at the next injection.
	var transcript []ChatMessage
	for _, msg := range messages {
		if msg.Role != "system" {
			transcript = append(transcript, msg)
		}
	}
	// A generated terminal answer is not a delivery fact. Adapters checkpoint
	// confirmed text separately; an interrupted successor must not inherit an
	// unsent answer (or a suffix of a segmented answer).
	if n := len(transcript); n > 0 && transcript[n-1].Role == "assistant" && len(transcript[n-1].ToolCalls) == 0 {
		transcript = transcript[:n-1]
	}
	if t.inputIndex < len(transcript) {
		transcript[t.inputIndex].Content = t.durable
	}
	if t.transcriptStart > len(transcript) {
		return // Keep the prepared checkpoint if context construction failed.
	}
	t.lane.mu.Lock()
	if t.lane.active == t {
		for _, input := range t.lane.checkpointInputs {
			index := t.transcriptStart + input.transcriptIndex
			if index >= 0 && index < len(transcript) {
				transcript[index].Content = input.durable
			}
		}
		t.lane.transcript = cloneMessages(transcript[t.transcriptStart:])
	}
	t.lane.mu.Unlock()
}

func (t *SessionTurn) finishSequence() {
	if t.lane == nil {
		return
	}
	if t.completion {
		t.finishSubagentCompletion()
		return
	}
	lane := t.lane
	lane.mu.Lock()
	lane.openGateLocked(t)
	if t.batchProbe {
		lane.removeProbeLocked(t)
		lane.mu.Unlock()
		t.cancel()
		return
	}
	if t.batchStaged && !t.batchAccepted {
		if lane.active == t {
			lane.active = nil
			for prior := t.previous; prior != nil; prior = prior.previous {
				if !prior.completion {
					lane.active = prior
					break
				}
			}
		}
		lane.removeProbeLocked(t)
		lane.unlinkTurnLocked(t)
		lane.mu.Unlock()
		t.cancel()
		return
	}
	lane.removeProbeLocked(t)
	defer lane.mu.Unlock()
	if lane.active == t {
		lane.active = nil
	}
	// Only an interrupted attempt hands its task state to a successor. A queued
	// ordinary wake starts a new task after this one has delivered its receipt;
	// retaining that ledger would report completed charges a second time.
	if lane.tail == t || !t.Interrupted() {
		lane.transcript = nil
		lane.transcriptTurns = nil
		lane.billing = nil
		lane.messageIDs = make(map[uint64]bool)
		lane.memoryWritten = false
		lane.skillInputs = nil
		lane.batchInputs = nil
		lane.checkpointInputs = nil
		lane.holdGate = nil
		lane.holdUntil = time.Time{}
	}
	lane.unlinkTurnLocked(t)
	t.cancel()
}

func (t *SessionTurn) finishSubagentCompletion() {
	s, lane := t.session, t.lane
	if s == nil || lane == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lane.mu.Lock()
	defer lane.mu.Unlock()
	// Never touch another turn's interrupted state; a later ordinary turn
	// can be waiting on this completion to take over that dialogue.
	lane.unlinkTurnLocked(t)
	if lane.tail == nil && lane.completionOnly && s.sequences[t.completionKey] == lane {
		delete(s.sequences, t.completionKey)
	}
	t.cancel()
}

func (s *SessionContext) cancelSequencesLocked() {
	for _, lane := range s.sequences {
		lane.mu.Lock()
		lane.interruptStreak = 0
		lane.holdUntil = time.Time{}
		for _, probe := range lane.probeQueue {
			probe.cancel()
		}
		lane.probeQueue = nil
		lane.signalProbeChangeLocked()
		lane.batchInputs = nil
		lane.checkpointInputs = nil
		lane.holdGate = nil
		if lane.active != nil {
			lane.active.cancel()
		}
		for t := lane.tail; t != nil; t = t.previous {
			t.cancel()
		}
		lane.mu.Unlock()
	}
}

// DropMessage removes only the caller's input, never another sender's tail.
func (s *SessionContext) DropMessage(id uint64) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	for i, seq := range s.historySeq {
		if seq == id {
			s.History = append(s.History[:i], s.History[i+1:]...)
			s.historySeq = append(s.historySeq[:i], s.historySeq[i+1:]...)
			return
		}
	}
}

func cloneProviderState(state *core.ProviderState) *core.ProviderState {
	if state == nil {
		return nil
	}
	copy := *state
	copy.Content = append(copy.Content[:0:0], state.Content...)
	return &copy
}

func cloneMessages(messages []ChatMessage) []ChatMessage {
	result := append([]ChatMessage(nil), messages...)
	for i := range result {
		result[i].ToolCalls = append([]ToolCall(nil), result[i].ToolCalls...)
		result[i].ProviderState = cloneProviderState(result[i].ProviderState)
		if parts, ok := result[i].Content.([]core.ContentPart); ok {
			parts = append([]core.ContentPart(nil), parts...)
			for j := range parts {
				if parts[j].ImageURL != nil {
					url := *parts[j].ImageURL
					parts[j].ImageURL = &url
				}
			}
			result[i].Content = parts
		}
	}
	return result
}

func (t *SessionTurn) memoryState(written bool) bool {
	if t == nil || t.lane == nil || t.completion {
		return written
	}
	t.lane.mu.Lock()
	defer t.lane.mu.Unlock()
	t.lane.memoryWritten = t.lane.memoryWritten || written
	return t.lane.memoryWritten
}

func runCanceled(ctx context.Context) bool {
	run, _ := RunContextFromContext(ctx)
	return ctx.Err() != nil || run.Turn.Interrupted() || run.subagentLifetime.canceled()
}
