package llm

import (
	"context"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// RunForDelivery is the legacy input adapter. The transcript stays with the
// turn. Only its trusted reply log receives final ACK correlation and any
// continuation state that can still be used after review.
func (e *Engine) RunForDelivery(messages []ChatMessage, run RunContext, replies *PublicReplyLog) agentservice.Delivery {
	return e.StreamForDelivery(messages, run, replies, nil)
}

// StreamForDelivery uses the same terminal decision as RunForDelivery. Only
// the reviewed answer is streamed; trusted notices remain terminal metadata.
// The aggregate is still needed for rendering and exact final ACK comparison.
func (e *Engine) StreamForDelivery(messages []ChatMessage, run RunContext, replies *PublicReplyLog, emit agentservice.ReplySink) agentservice.Delivery {
	if emit == nil {
		return e.RunMessagesWithContext(messages, run).delivery(replies, run.Awareness)
	}
	// Some standalone legacy engines allow an absent controller. They cannot
	// certify an answer for a stream, even if their non-streaming caller can.
	if replies == nil || e.Security == nil {
		return agentservice.Delivery{Silent: true, Error: pluginlife.ErrOperation}
	}
	result := e.runMessagesWithContext(messages, run, func(ctx context.Context, result *AgentRunResult) {
		// A final model message distinguishes an answer from a local notice.
		// It can contain the original draft: never use its text as output.
		if result.finalMessage == nil || result.Silent || result.OutputBlocked || result.Banned || result.Error != nil || strings.TrimSpace(result.Content) == "" {
			return
		}
		spoke := replies.SpokeText() != ""
		if run.Awareness && spoke || (run.Awareness || spoke) && IsPlaceholderFinal(result.Content) {
			return
		}
		current, _ := RunContextFromContext(ctx)
		live := func() error {
			if err := e.validateAccess(ctx, current).Error; err != nil {
				return err
			}
			if e.subagentEpochStale(current) || runCanceled(ctx) {
				return context.Canceled
			}
			if current.modelRetired() {
				return pluginlife.ErrRetired
			}
			return nil
		}
		output, cancel := context.WithCancel(reviewContext(ctx))
		defer cancel()
		if err := emit.WriteReviewed(output, result.Content, live); err != nil {
			result.discardDraft("output_interrupted", err)
		}
	})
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
