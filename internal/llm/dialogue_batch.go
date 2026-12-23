package llm

import (
	"slices"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// dialogueBatchInput is the request-local material of one accepted user input.
// It survives cancellation only in the in-memory lane until a provider request
// succeeds; none of it is written to durable history.
type dialogueBatchInput struct {
	turn            *SessionTurn
	prompt          any
	durable         string
	notice          string
	attachments     []core.ContentPart
	replyContext    string
	replyKnown      bool
	transcriptIndex int
}

type dialogueCheckpointInput struct {
	transcriptIndex int
	durable         string
}

func cloneContentParts(parts []core.ContentPart) []core.ContentPart {
	if len(parts) == 0 {
		return nil
	}
	result := slices.Clone(parts)
	for i := range result {
		if result[i].ImageURL != nil {
			url := *result[i].ImageURL
			result[i].ImageURL = &url
		}
	}
	return result
}

func (s *SessionContext) recordDialogueBatchInput(turn *SessionTurn, prompt any, durable, notice string, attachments []core.ContentPart, replyContext string, replyKnown bool) {
	if s == nil || turn == nil || turn.completion {
		return
	}
	lane := turn.lane
	if lane == nil {
		return
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if turn.batchRecorded {
		return
	}
	turn.batchPrompt = prompt
	turn.batchDurable = durable
	turn.batchNotice = notice
	turn.batchImages = cloneContentParts(attachments)
	turn.batchReplyContext = strings.TrimSpace(replyContext)
	turn.batchReplyContextKnown = replyKnown
	turn.batchRecorded = true
	lane.batchInputs = append(lane.batchInputs, dialogueBatchInput{
		turn:            turn,
		prompt:          turn.batchPrompt,
		durable:         turn.batchDurable,
		notice:          turn.batchNotice,
		attachments:     cloneContentParts(turn.batchImages),
		replyContext:    turn.batchReplyContext,
		replyKnown:      turn.batchReplyContextKnown,
		transcriptIndex: turn.batchTranscriptIndex,
	})
	lane.checkpointInputs = append(lane.checkpointInputs, dialogueCheckpointInput{
		transcriptIndex: turn.batchTranscriptIndex,
		durable:         turn.batchDurable,
	})
	sort.Slice(lane.batchInputs, func(i, j int) bool {
		return lane.batchInputs[i].transcriptIndex < lane.batchInputs[j].transcriptIndex
	})
	sort.Slice(lane.checkpointInputs, func(i, j int) bool {
		return lane.checkpointInputs[i].transcriptIndex < lane.checkpointInputs[j].transcriptIndex
	})
}

func (s *SessionContext) updateDialogueBatchNotice(turn *SessionTurn, notice string) {
	if s == nil || turn == nil || turn.lane == nil {
		return
	}
	lane := turn.lane
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if !turn.batchRecorded {
		return
	}
	turn.batchNotice = notice
	for i := range lane.batchInputs {
		if lane.batchInputs[i].turn == turn {
			lane.batchInputs[i].notice = notice
			return
		}
	}
}

func (lane *executionSequence) consumeBatchInputsLocked(through int) {
	if len(lane.batchInputs) == 0 {
		return
	}
	kept := lane.batchInputs[:0]
	for _, input := range lane.batchInputs {
		if input.transcriptIndex > through {
			kept = append(kept, input)
		}
	}
	for i := len(kept); i < len(lane.batchInputs); i++ {
		lane.batchInputs[i] = dialogueBatchInput{}
	}
	lane.batchInputs = kept
}

func (lane *executionSequence) batchInputsSnapshot() []dialogueBatchInput {
	if lane == nil {
		return nil
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if len(lane.batchInputs) == 0 {
		return nil
	}
	return slices.Clone(lane.batchInputs)
}

// applyBatchContext folds request-local metadata of all accepted inputs waiting
// for this model call into the run's private message snapshot. It runs once per
// run; later tool iterations retain the same merged warnings and attachments.
func (r *dialogueRun) applyBatchContext() {
	if r == nil || r.batchApplied {
		return
	}
	r.batchApplied = true
	turn := r.runCtx.Turn
	if turn == nil || turn.lane == nil {
		if len(r.runCtx.DialogueAttachments) > 0 {
			r.batchCurrentAttachments = cloneContentParts(r.runCtx.DialogueAttachments)
			attachToLastUserMessage(r.messages, r.batchCurrentAttachments)
		}
		return
	}
	inputs := turn.lane.batchInputsSnapshot()
	if len(inputs) == 0 {
		if len(r.runCtx.DialogueAttachments) > 0 {
			r.batchCurrentAttachments = cloneContentParts(r.runCtx.DialogueAttachments)
			attachToLastUserMessage(r.messages, r.batchCurrentAttachments)
		}
		return
	}
	lastUser := -1
	for i := len(r.messages) - 1; i >= 0; i-- {
		if r.messages[i].Role == "user" {
			lastUser = i
			break
		}
	}
	currentTranscriptIndex := -1
	for _, input := range inputs {
		if input.turn == turn {
			currentTranscriptIndex = input.transcriptIndex
			break
		}
	}
	if lastUser < 0 || currentTranscriptIndex < 0 {
		return
	}
	// RunMessagesWithContext may prepend the memory system message and history
	// may contain other lanes, so anchor the lane transcript at the current
	// input (always the last user message) rather than at index zero.
	transcriptBase := lastUser - currentTranscriptIndex
	for _, input := range inputs {
		if r.hasRunCtx {
			mergeSecurityNotice(&r.runCtx, input.notice)
		}
		index := transcriptBase + input.transcriptIndex
		if index < 0 || index >= len(r.messages) || r.messages[index].Role != "user" {
			continue
		}
		content := r.messages[index].Content
		if input.turn == inputs[len(inputs)-1].turn {
			content = input.prompt
		} else {
			content = withPreviousReplyContext(content, input.prompt, input.replyContext, input.replyKnown)
		}
		if len(input.attachments) > 0 {
			content = withContentAttachments(content, input.attachments)
		}
		if content != nil {
			r.messages[index].Content = content
		}
		if input.turn == turn && len(input.attachments) > 0 {
			r.batchCurrentAttachments = cloneContentParts(input.attachments)
		}
	}
}

func withContentAttachments(content any, attachments []core.ContentPart) any {
	if len(attachments) == 0 {
		return content
	}
	parts := cloneContentParts(attachments)
	switch value := content.(type) {
	case string:
		return append([]core.ContentPart{{Type: string(core.ContentPartTypeText), Text: value}}, parts...)
	case []core.ContentPart:
		return append(cloneContentParts(value), parts...)
	default:
		return content
	}
}

func attachToLastUserMessage(messages []ChatMessage, attachments []core.ContentPart) {
	if len(attachments) == 0 {
		return
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			messages[i].Content = withContentAttachments(messages[i].Content, attachments)
			return
		}
	}
}

func (r *dialogueRun) restoreCurrentBatchAttachments() {
	if len(r.batchCurrentAttachments) == 0 {
		return
	}
	for i := range r.messages {
		if r.messages[i].dialogueAttachmentOrigin {
			r.messages[i].Content = withContentAttachments(r.messages[i].Content, r.batchCurrentAttachments)
			return
		}
	}
	attachToLastUserMessage(r.messages, r.batchCurrentAttachments)
}

// Earlier coalesced inputs keep their durable prompt and only carry the
// vetted reply context that is specific to that message. Shared group
// summaries/recent context come from the latest turn once.
func withPreviousReplyContext(content, requestPrompt any, vettedReply string, replyKnown bool) any {
	base, ok := content.(string)
	if !ok {
		return content
	}
	if replyKnown && strings.TrimSpace(vettedReply) == "" {
		return content
	}
	if reply := strings.TrimSpace(vettedReply); reply != "" {
		if strings.Contains(base, reply) {
			return content
		}
		return base + "\n\n<reply_context>\n" + reply + "\n</reply_context>"
	}
	prompt, ok := requestPrompt.(string)
	if !ok {
		return content
	}
	const open, closeTag = "<reply_context>", "</reply_context>"
	endTag := strings.LastIndex(prompt, closeTag)
	if endTag < 0 {
		return content
	}
	start := strings.LastIndex(prompt[:endTag], open)
	if start < 0 {
		return content
	}
	block := prompt[start : endTag+len(closeTag)]
	if strings.Contains(base, block) {
		return content
	}
	return base + "\n\n" + block
}
