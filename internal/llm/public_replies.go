package llm

import (
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
)

// IsPlaceholderFinal reports whether a final model answer has no speakable
// content: blank, punctuation-only, or a bare placeholder token such as
// "(empty)". Adapters consult it only after a confirmed delivery in the same
// turn, so such text is dropped instead of being sent as an extra message.
func IsPlaceholderFinal(text string) bool {
	body := strings.TrimFunc(strings.TrimSpace(text), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	if body == "" {
		return true
	}
	switch strings.ToLower(body) {
	case "empty", "null", "none", "nil", "n/a", "undefined":
		return true
	}
	return false
}

// PublicReplyLog separates confirmed delivery facts from a cancellable attempt.
// Late transport confirmations may arrive after Finish; they remain public but
// cannot mutate the attempt's transcript or temporary-history bookkeeping.
type PublicReplyLog struct {
	mu      sync.Mutex
	session *SessionContext
	epoch   uint64
	closed  bool
	ids     []uint64
	texts   []string
	// Fallback history and final-callback side effects have separate ownership:
	// CommitDelivered records history but does not enqueue automatic extraction.
	fallbackText  string
	finalAccepted bool
	finalID       uint64
	finalMessage  *core.ChatMessage
	deliveryRef   observation.DeliveryRef
	// A committed history body can be raw structured JSON. Only separately
	// recorded ACK text proves that it matches the model's visible response.
	acknowledgedFinalText *string
	// confirmed records a platform-acknowledged public send even when it has no
	// speakable text (image, file, audio). It is separate from texts so media-only
	// deliveries are not mistaken for silence.
	confirmed bool
	// imageKeys holds one console preview key per image placeholder across the
	// recorded texts, in order, so the final history entry can be paired.
	imageKeys []string
	// visibles and comparable run parallel to texts: what the user actually saw
	// for each recorded reply, used only to tell whether a final restates it.
	// A reply whose rendering cannot be compared as plain text (media, mentions,
	// differing decoration) is flagged not comparable and never matches a final;
	// the flag is separate from the text so no text can collide with a marker.
	visibles   []RenderedReply
	comparable []bool
}

// RenderedReply is one outbound message as the user saw it: the reply/@
// decoration actually attached and the plain text actually sent.
type RenderedReply struct {
	Decoration string
	Text       string
}

func NewPublicReplyLog(session *SessionContext, epoch uint64) *PublicReplyLog {
	return &PublicReplyLog{session: session, epoch: epoch}
}

// NewTransientReplyLog tracks what a turn delivered without ever publishing it
// to a session. Temporary conversations use it: the delivery facts still drive
// the turn's own decisions (silence, placeholders), but history stays untouched.
func NewTransientReplyLog() *PublicReplyLog {
	return &PublicReplyLog{}
}

// SetFinalMessage retains the original provider response without publishing it.
// Only identical confirmed text may inherit its opaque continuation state.
func (p *PublicReplyLog) SetFinalMessage(message *core.ChatMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setFinalMessageLocked(message)
}

func (p *PublicReplyLog) setFinalMessageLocked(message *core.ChatMessage) {
	p.finalMessage = nil
	if message == nil || message.Role != core.RoleAssistant || len(message.ToolCalls) != 0 {
		return
	}
	text, ok := message.Content.(string)
	if !ok {
		return
	}
	p.finalMessage = &core.ChatMessage{Role: core.RoleAssistant, Content: text, ProviderState: cloneProviderState(message.ProviderState)}
}

// The caller holds the reply-log mutex. Rewritten or partial text must not
// inherit reasoning/signatures bound to a different provider message.
func (p *PublicReplyLog) finalMessageForText(text string) core.ChatMessage {
	message := core.ChatMessage{Role: core.RoleAssistant, Content: text}
	// A tool may have sent the same archive text as an unsent answer, or
	// even the literal JSON of a final that was rendered as plain text.
	if p.finalMessage != nil && p.finalMessage.Content == text && p.acknowledgedFinalText != nil && *p.acknowledgedFinalText == text {
		message.ProviderState = cloneProviderState(p.finalMessage.ProviderState)
	}
	return message
}

// Awareness already records each sent part for history and compaction. Only
// after every direct send succeeded can it confirm the assembled final body
// without publishing a second history entry through RecordFinalProgress.
func (p *PublicReplyLog) acknowledgeDirectFinal(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed && p.acknowledgedFinalText == nil {
		p.acknowledgedFinalText = &text
	}
}

// RecordFinalProgress publishes the cumulative confirmed prefix as one history
// entry and checkpoints it in the originating live turn. Both projections are
// atomic with PrepareTurnMessages, so a successor sees it once, after the
// originating input and before the successor's input.
// Late confirmations are queued for the next preparation boundary; they never
// rewrite a successor's already-running transcript.
func (p *PublicReplyLog) RecordFinalProgress(text string, turn *SessionTurn) {
	if p.session == nil || strings.TrimSpace(text) == "" {
		return
	}
	p.session.WithEpochCommit(p.epoch, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.finalAccepted {
			return
		}
		p.acknowledgedFinalText = &text
		p.session.mu.Lock()
		defer p.session.unlockCheckpoint()
		message := p.updateFinalLocked(text, !p.hasUncomparableDelivery())
		if turn == nil || turn.lane == nil || turn.completion {
			return
		}
		lane := turn.lane
		lane.mu.Lock()
		defer lane.mu.Unlock()
		lane.recordFinalProgress(turn, p.finalID, ChatMessage{Role: string(message.Role), Content: message.Content, ProviderState: message.ProviderState})
	})
}

// The caller holds both the reply-log and session mutexes.
// keysMayMove is whether the final may take over the recorded replies' preview
// keys, i.e. it stands in for those deliveries rather than being a separate message.
func (p *PublicReplyLog) updateFinalLocked(text string, keysMayMove bool) core.ChatMessage {
	message := p.finalMessageForText(text)
	for i, id := range p.session.historySeq {
		if p.finalID != 0 && id == p.finalID {
			p.session.History[i].Content = text
			p.session.History[i].ProviderState = message.ProviderState
			p.applyImageKeysLocked(text, keysMayMove)
			return message
		}
	}
	p.finalID = p.session.addMessageLocked(message)
	p.applyImageKeysLocked(text, keysMayMove)
	return message
}

func (p *PublicReplyLog) Record(text string, compact func(live bool)) {
	p.RecordWithImages(text, nil, compact)
}

// RecordWithImages is Record with one console preview key per image placeholder
// in text ("" when unavailable).
func (p *PublicReplyLog) RecordWithImages(text string, imageKeys []string, compact func(live bool)) {
	p.RecordDelivery(text, &RenderedReply{Text: text}, imageKeys, compact)
}

// RecordDelivery is RecordWithImages for adapters whose history text differs
// from what the user saw. visible is the delivery as rendered; nil means it
// cannot be compared (media, stickers), so no final restates it.
func (p *PublicReplyLog) RecordDelivery(text string, rendered *RenderedReply, imageKeys []string, compact func(live bool)) {
	if strings.TrimSpace(text) == "" {
		return
	}
	isComparable := rendered != nil
	var visible RenderedReply
	if isComparable {
		visible = *rendered
	}
	if p.session == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.closed {
			p.texts = append(p.texts, text)
			p.visibles = append(p.visibles, visible)
			p.comparable = append(p.comparable, isComparable)
		}
		return
	}
	p.session.WithEpochCommit(p.epoch, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		id := p.session.AddMessageAtEpoch(core.ChatMessage{Role: core.RoleAssistant, Content: text}, p.epoch)
		if id == 0 {
			return
		}
		p.session.SetHistoryImageKeys(id, imageKeys)
		if !p.closed {
			p.ids = append(p.ids, id)
			p.texts = append(p.texts, text)
			p.visibles = append(p.visibles, visible)
			p.comparable = append(p.comparable, isComparable)
			p.imageKeys = append(p.imageKeys, alignImageKeys(text, imageKeys)...)
		}
		if compact != nil {
			compact(!p.closed)
		}
	})
}

// WithEpochCommit makes public history, compaction and extraction admission one
// reset boundary. The callback must not reset the session or perform network I/O.
func (s *SessionContext) WithEpochCommit(epoch uint64, commit func()) bool {
	s.resetMu.Lock()
	defer s.resetMu.Unlock()
	if epoch != 0 && s.Epoch() != epoch {
		return false
	}
	commit()
	return true
}

func (p *PublicReplyLog) Text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.texts, "\n")
}

// CommitFinal replaces provisional replies atomically so concurrent readers
// never observe both the provisional and final copies of a tool-only answer.
// True admits the final callback's compaction/extraction exactly once, even if
// CommitDelivered already archived the same text. A distinct late final remains
// a new public delivery and is appended without removing fallback history.
func (p *PublicReplyLog) CommitFinal(text string, interrupted bool) bool {
	return p.CommitFinalVisible(text, []RenderedReply{{Text: text}}, interrupted)
}

// CommitFinalVisible is CommitFinal for adapters whose history text differs from
// what the user actually saw (e.g. a structured plain-text final). visible is
// the final's outbound messages as rendered, used only to decide whether it
// merely restates the replies already delivered; empty means it cannot be
// compared, so it never does.
func (p *PublicReplyLog) CommitFinalVisible(text string, visible []RenderedReply, interrupted bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == nil {
		return false
	}
	if p.finalAccepted || !p.commitFinalLocked(text, interrupted, p.finalRepeatsRecorded(visible)) {
		return false
	}
	p.finalAccepted = true
	return true
}

// CommitDeliveredFinal archives text that is itself the recorded deliveries
// (a turn whose only output was tool sends), so it always replaces them.
func (p *PublicReplyLog) CommitDeliveredFinal(text string, interrupted bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == nil {
		return false
	}
	if p.finalAccepted || !p.commitFinalLocked(text, interrupted, true) {
		return false
	}
	p.finalAccepted = true
	return true
}

// CommitDelivered finalizes confirmed tool-only output on every proactive exit,
// including silence and errors. A previously committed final answer wins; an
// old epoch must never restore history after a session reset.
func (p *PublicReplyLog) CommitDelivered() {
	if p.session == nil {
		return
	}
	p.session.WithEpochCommit(p.epoch, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.closed && p.finalID == 0 && len(p.texts) > 0 {
			text := strings.Join(p.texts, "\n")
			if p.commitFinalLocked(text, false, true) {
				p.fallbackText = text
			}
		}
	})
}

// replace reports whether text restates the recorded replies, in which case the
// provisional entries give way to it.
func (p *PublicReplyLog) commitFinalLocked(text string, interrupted, replace bool) bool {
	p.session.mu.Lock()
	defer p.session.unlockCheckpoint()
	if p.epoch != 0 && p.session.epoch != p.epoch {
		return false
	}
	if p.fallbackText != "" && p.fallbackText == text {
		return true
	}
	// Provisional entries are only a stand-in for a final answer that repeats
	// them. A distinct final (e.g. a progress note sent before a sub-agent call,
	// then the sub-agent's result) is a separate public message: the earlier
	// text was really delivered and must stay in history.
	if !interrupted && replace {
		for _, id := range p.ids {
			for i, seq := range p.session.historySeq {
				if seq == id {
					p.session.History = append(p.session.History[:i], p.session.History[i+1:]...)
					p.session.historySeq = append(p.session.historySeq[:i], p.session.historySeq[i+1:]...)
					break
				}
			}
		}
	}
	p.ids = nil
	p.closed = true
	// Preview keys follow the deliveries only when the final replaced them; if
	// they stay in history (distinct or interrupted), they keep their own keys.
	keysMayMove := replace && !interrupted
	if p.finalID != 0 {
		p.updateFinalLocked(text, keysMayMove)
	} else {
		id := p.session.addMessageLocked(p.finalMessageForText(text))
		if keysMayMove && p.imageKeysMatch(text) {
			p.session.setHistoryImageKeysLocked(id, p.imageKeys)
		}
	}
	return true
}

// finalRepeatsRecorded reports whether the final restates what was delivered:
// either it is the same sequence of rendered messages, or one message with the
// same decoration whose text is the delivered texts joined by one or two newlines.
func (p *PublicReplyLog) finalRepeatsRecorded(visible []RenderedReply) bool {
	if len(p.texts) == 0 {
		return true
	}
	if len(visible) == 0 || p.hasUncomparableDelivery() {
		return false
	}
	if slices.Equal(visible, p.visibles) {
		return true
	}
	if len(visible) != 1 {
		return false
	}
	texts := make([]string, len(p.visibles))
	for i, delivered := range p.visibles {
		if delivered.Decoration != visible[0].Decoration {
			return false
		}
		texts[i] = delivered.Text
	}
	return visible[0].Text == strings.Join(texts, "\n") || visible[0].Text == strings.Join(texts, "\n\n")
}

// imageKeysMatch reports whether the recorded keys pair with text's placeholders.
// Beyond the placeholder count, the final text must be exactly the recorded
// replies joined, so keys are never borrowed by a different text.
func (p *PublicReplyLog) imageKeysMatch(text string) bool {
	if len(p.imageKeys) == 0 || !anyImageKey(p.imageKeys) || CountImagePlaceholders(text) != len(p.imageKeys) {
		return false
	}
	return text == strings.Join(p.texts, "\n") || text == strings.Join(p.texts, "\n\n")
}

// The caller holds both the reply-log and session mutexes.
func (p *PublicReplyLog) applyImageKeysLocked(text string, keysMayMove bool) {
	if p.finalID == 0 {
		return
	}
	// Equal text is not enough: a literal "[image a.png]" sent after a real image
	// is a different message and must not borrow the image's key.
	if keysMayMove && p.imageKeysMatch(text) {
		p.session.setHistoryImageKeysLocked(p.finalID, p.imageKeys)
		return
	}
	// The final grew past the recorded replies (or was rewritten): keys borrowed
	// by an earlier progress snapshot belong to the delivered entries only.
	p.session.setHistoryImageKeysLocked(p.finalID, nil)
}

// Finish closes the attempt. Replies the platform already acknowledged are real
// public facts, so they stay in history whether or not a final answer was
// committed (e.g. the final send was rejected); only a committed final that
// restates them replaces them, in commitFinalLocked.
func (p *PublicReplyLog) Finish(interrupted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
}

// NoteConfirmed marks that the platform acknowledged a public send in this
// attempt. Call it only after the ACK succeeds.
func (p *PublicReplyLog) NoteConfirmed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.confirmed = true
}

// Confirmed reports whether any public send in this attempt was acknowledged,
// including sends with no textual content.
func (p *PublicReplyLog) Confirmed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.confirmed
}

// SpokeText is the history-facing record of what the turn publicly did before a
// terminal silence: the delivered text when there is any, a neutral marker for a
// confirmed non-text send, and "" when nothing was delivered.
func (p *PublicReplyLog) SpokeText() string {
	if text := p.Text(); text != "" {
		return text
	}
	if p.Confirmed() {
		return "[已发送非文本消息]"
	}
	return ""
}

// hasUncomparableDelivery reports whether any recorded reply has no comparable
// plain rendering (media, mentions); such a delivery is never replaced by a final.
func (p *PublicReplyLog) hasUncomparableDelivery() bool {
	return slices.Contains(p.comparable, false)
}
