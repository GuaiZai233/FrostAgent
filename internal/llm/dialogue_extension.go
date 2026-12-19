package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// DialoguePolicy is a synchronous host adapter, not a tool result or event
// listener. It receives no message text, tool arguments, IDs or credentials.
// A decision can add transient guidance, request a bounded retry, decline a
// delivery or ask to prepare an eligible pair. It cannot authorize a send.
type DialoguePolicy func(context.Context, PolicyEvent) (PolicyDecision, error)

type PolicyEvent struct {
	Event     string `json:"event"`
	Activity  string `json:"activity"`
	Mode      string `json:"mode"`
	Tool      string `json:"tool"`
	Next      string `json:"next"`
	Attempts  int    `json:"attempts"`
	Sticker   bool   `json:"sticker"`
	Enforcing bool   `json:"enforcing"`
	Marker    bool   `json:"marker"`
	Silent    bool   `json:"silent"`
	WillSend  bool   `json:"willSend"`
	Conflict  bool   `json:"conflict"`
}

type PolicyDecision struct {
	Prompt      string `json:"prompt"`
	Enforcement string `json:"enforcement"`
	Attempts    int    `json:"attempts"`
	Enforcing   bool   `json:"enforcing"`
	Retry       bool   `json:"retry"`
	Reply       string `json:"reply"`
	Pair        bool   `json:"pair"`
	Block       string `json:"block"`
}

// A slot belongs to one Engine. Replacing its immutable provider also
// invalidates per-run state; no callback runs under a switch/registry lock.
type dialoguePolicySlot struct {
	mu                sync.Mutex
	current           atomic.Pointer[policyProvider]
	native            []toolruntime.Handle
	originals         []ToolExecutor
	describeCompanion func(string) string
}

type policyProvider struct {
	decide                          DialoguePolicy
	tool, companion, marker, action string
	handle                          toolruntime.Handle
	guidance                        string
	legacy                          *stickerActivityState
	identity                        *byte
}

func (e *Engine) policyProvider() *policyProvider {
	if p := e.policy.current.Load(); p != nil {
		return p
	}
	e.policy.current.CompareAndSwap(nil, e.nativePolicy())
	return e.policy.current.Load()
}

// Read outside the switch's admission-bit updates. Never hold the slot lock
// over a policy call, settings access or any other live check.
func (e *Engine) publishedPolicy() *policyProvider {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	return e.policyProvider()
}

func (e *Engine) observePolicy(event PolicyEvent) {
	if e == nil {
		return
	}
	if p := e.publishedPolicy(); p.decide != nil {
		_, _ = p.decide(context.Background(), event)
	}
}

// policyTurn is private to one conversation run, not shared between sessions.
// Only the request that advertised the provider's live tool can use its policy.
type policyTurn struct {
	provider  *policyProvider
	request   toolRequest
	attempts  int
	enforcing bool
}

func (r *dialogueRun) bindPolicy(request toolRequest) {
	p := r.engine.policyProvider()
	if !r.hasRunCtx || r.runCtx.Mock || r.runCtx.Proactive || p.decide == nil || !request.snapshot.Has(p.tool) ||
		(p.handle.ID() != 0 && !request.snapshot.Owns(p.handle, p.tool)) {
		r.policy = policyTurn{}
		return
	}
	if r.policy.provider != p {
		r.policy = policyTurn{provider: p}
	}
	r.policy.request = request
}

func (r *dialogueRun) decide(event PolicyEvent) PolicyDecision {
	s := &r.policy
	p := s.provider
	if p == nil {
		return PolicyDecision{}
	}
	valid := func() bool {
		return p == r.engine.policyProvider() && s.request.snapshot.Available(s.request.ctx, p.tool)
	}
	if !valid() {
		*s = policyTurn{}
		return PolicyDecision{}
	}
	event.Attempts, event.Enforcing = s.attempts, s.enforcing
	const maxPolicyDecisionBytes = 64 << 10
	d, err := p.decide(s.request.ctx, event)
	if err != nil || !valid() || d.Attempts < 0 || d.Attempts > 4 || len(d.Prompt)+len(d.Enforcement)+len(d.Block)+len(d.Reply) > maxPolicyDecisionBytes {
		*s = policyTurn{}
		return PolicyDecision{}
	}
	if event.Event == "prepare" || event.Event == "reply" || event.Event == "batch" {
		s.attempts, s.enforcing = d.Attempts, d.Enforcing
	}
	return d
}

// A disabled or unavailable provider cannot leave an instruction in the
// companion tool's definition. Work on this request's detached copy only.
func (e *Engine) applyToolGuidance(tools []core.Tool, p *policyProvider) {
	if e.policyProvider().legacy != nil {
		return
	}
	for i := range tools {
		if tools[i].Name != "send_message" {
			continue
		}
		var guidance string
		if p != nil {
			guidance = p.guidance
		}
		tools[i].Description = e.companionDescription(tools[i].Description, guidance)
	}
}

func (e *Engine) companionDescription(base, guidance string) string {
	if describe := e.policy.describeCompanion; describe != nil {
		return describe(guidance)
	}
	if guidance != "" {
		return base + " " + guidance
	}
	return base
}

func (r *dialogueRun) pairRequested(calls []core.ToolCall) bool {
	p := r.policy.provider
	if p == nil {
		p = r.requestedPair
	}
	if p == nil || len(calls) < 2 || calls[0].Function.Name != p.companion || calls[1].Function.Name != p.tool {
		return false
	}
	decision := r.decide(PolicyEvent{Event: "pair", Tool: p.companion, Next: p.tool})
	// A retired callback must not run again. Preserve its explicit request-time
	// intent so the dispatcher won't release the first half of a required pair.
	return decision.Pair || (r.policy.provider == nil && r.requestedPair == p)
}

func (r *dialogueRun) retryReply(i int, text string, silent, willSend bool) bool {
	p := r.policy.provider
	if p == nil {
		return false
	}
	marker := strings.TrimSpace(text) == p.marker
	// decide clears the turn if its provider retired during the request. The
	// original request can still identify an internal reply, never grant grace.
	requestedMarker := marker && r.policy.enforcing
	d := r.decide(PolicyEvent{Event: "reply", Marker: marker, Silent: silent, WillSend: willSend,
		Sticker: r.runCtx.AdapterID == "onebot" && hasStickerImage(text)})
	if requestedMarker && r.policy.provider == nil {
		r.messages = r.messages[:len(r.messages)-1]
		return true
	}
	if d.Retry && d.Reply != "" {
		r.messages = r.messages[:len(r.messages)-1]
		r.acknowledgePolicy(i, d.Reply)
	}
	return d.Retry
}

// Confirmation previews include instructions valid only for the provider
// that produced them. This marks data for removal, never for execution. Bind
// by position, not by a potentially duplicated model-supplied tool call ID.
func (r *dialogueRun) markPolicyPreview(index int, name, result string) {
	p := r.policy.provider
	if p == nil || name != p.tool {
		return
	}
	if isPolicyPreview(result) {
		r.policyReplies[index] = p.identity
	}
}

func isPolicyPreview(result string) bool {
	body, _, _ := strings.Cut(result, "\n(ref_id: ")
	var preview struct {
		Hint       string     `json:"hint"`
		Candidates []struct{} `json:"candidates"`
	}
	return json.Unmarshal([]byte(body), &preview) == nil && preview.Hint != "" && preview.Candidates != nil
}

// Remove retired instructions from the model view, not the audit trail.
// Real calls still need their replies; only a synthetic pair can disappear.
func (r *dialogueRun) withoutRetiredNotes(messages []ChatMessage) []ChatMessage {
	var active *byte
	if p := r.policy.provider; p != nil {
		active = p.identity
	}
	var filtered []ChatMessage
	for i, m := range messages {
		if m.policyOwner != nil && m.policyOwner != active {
			if filtered == nil {
				filtered = make([]ChatMessage, i, len(messages))
				copy(filtered, messages[:i])
			}
			if m.policySynthetic {
				continue
			}
			if isPolicyPreview(contentToText(m.Content)) {
				m.Content = "先前工具提示已失效。"
			} else {
				m.Content = "本次操作未执行。"
			}
		}
		if filtered != nil {
			filtered = append(filtered, m)
		}
	}
	if filtered != nil {
		return filtered
	}
	return messages
}

func (r *dialogueRun) acknowledgePolicy(i int, reply string) {
	name, owner := r.policy.provider.action, r.policy.provider.identity
	id := fmt.Sprintf("internal_%s_%d", name, i)
	r.messages = append(r.messages,
		ChatMessage{policyOwner: owner, policySynthetic: true, Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: id, Type: "function", Function: ToolCallFunction{Name: name, Arguments: "{}"}}}},
		ChatMessage{policyOwner: owner, policySynthetic: true, Role: "tool", ToolCallID: id, Content: reply})
}
