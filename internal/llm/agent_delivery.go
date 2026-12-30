package llm

import "github.com/GuaiZai233/FrostAgent/internal/agentservice"

// RunForDelivery is the legacy input adapter. The transcript stays with the
// turn. Only its trusted reply log receives final ACK correlation and any
// continuation state that can still be used after review.
func (e *Engine) RunForDelivery(messages []ChatMessage, run RunContext, replies *PublicReplyLog) agentservice.Delivery {
	result := e.RunMessagesWithContext(messages, run)
	return result.delivery(replies, run.Awareness)
}

func (r AgentRunResult) delivery(replies *PublicReplyLog, awareness bool) agentservice.Delivery {
	replies.mu.Lock()
	replies.deliveryRef = r.deliveryRef
	replies.finalMessage = nil
	// An awareness turn with a confirmed tool reply never delivers a second
	// answer. Its deferred history commit must not pick up the unused state.
	if m := r.finalMessage; m != nil && !r.OutputBlocked && !r.Silent && r.Error == nil &&
		(!awareness || (len(replies.texts) == 0 && !IsPlaceholderFinal(r.Content))) {
		if text, ok := m.Content.(string); ok && text == r.Content {
			replies.setFinalMessageLocked(m)
		}
	}
	replies.mu.Unlock()
	return agentservice.Delivery{
		Content: r.Content, MemoryWritten: r.MemoryWritten, Silent: r.Silent, StaySilentCalled: r.StaySilentCalled,
		Banned: r.Banned, OutputBlocked: r.OutputBlocked, Usage: r.Usage, Error: r.Error, LLMFailed: r.LLMFailed,
	}
}

// ObserveFinalACK is called once per confirmed final platform action. A
// delivery result by itself cannot acknowledge anything, even after copying.
func (e *Engine) ObserveFinalACK(replies *PublicReplyLog) {
	replies.mu.Lock()
	ref := replies.deliveryRef
	replies.mu.Unlock()
	e.observations.Confirm(ref)
}
