// Package agent coordinates one foreground run. It does not own an instance,
// a provider implementation, a tool registry or a transport.
package agent

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const (
	StaySilentToolName    = "stay_silent"
	AssistantSilentMarker = "<assistant_silent />"
)

// Decision is host control flow, never decoded from model or tool output.
// The zero value permits the next step. Unknown decisions fail closed.
type Decision uint8

const (
	Continue Decision = iota
	Finish
	Silent
	Ban
	Cancel
	Failure
	ModelFailure
	SettlementFailure
	EmptyTruncation
	Exhausted
)

// Control is separate from model-visible tool data. Reason distinguishes e.g.
// an invalidated epoch from a canceled context or voluntary silence.
type Control struct {
	Decision      Decision
	Content       string
	Reason        string
	Error         error
	OutputBlocked bool
	// Certain interrupted/failed attempts historically return no local usage.
	// Settled billing, if any, is independently authoritative in the finalizer.
	OmitUsage bool
}

type Result struct {
	Control
	FinalMessage  *core.ChatMessage
	Usage         core.Usage
	MemoryWritten bool
}

// Request binds the model-visible definitions and the only dispatcher allowed
// to act on that response. A retry must obtain a fresh pair from Prepare.
type Request struct {
	Chat  core.ChatRequest
	Tools ToolDispatcher
}

// ModelGateway accounts for one call to the host's core.LLMProvider. A
// settlement error is distinct from a failed call: usage and a text-only
// response are still valid, but no tool from that response may be dispatched.
type ModelGateway func(context.Context, int, core.ChatRequest) ModelResult

type ModelResult struct {
	Response        *core.ChatResponse
	SettlementError error
	Control         Control
}

type ToolDispatcher interface {
	Preflight(calls []core.ToolCall, replyDelivered bool) bool
	// Dispatch consumes one call or an atomic prefix (e.g. a paired delivery).
	// On Continue it returns exactly one ordered reply per consumed call.
	Dispatch(ctx context.Context, pending []core.ToolCall) ToolResult
}

type ToolResult struct {
	Replies        []ToolReply
	Control        Control
	MemoryWritten  bool
	ReplyDelivered bool
}

type ToolReply struct {
	Content      string
	HistoryRefID string
}

// Hooks belong to a single run. The host keeps the rich transcript (including
// private attachment and checkpoint metadata) and applies its output policy.
// A continued Reply or an AfterBatch returning true requests one extra round.
type Hooks struct {
	Prepare     func(context.Context, int) (Request, Control)
	Interrupted func(context.Context) bool
	Append      func(core.ChatMessage, string)
	Reply       func(context.Context, int, string) Control
	AfterBatch  func(iteration int, conflict string) bool
}

type Engine struct {
	Model                 ModelGateway
	Hooks                 Hooks
	MaxIterations         int
	MaxExtraIterations    int
	ContinueAfterDelivery bool
}

func (e Engine) canceled(ctx context.Context) bool {
	return ctx.Err() != nil || e.Hooks.Interrupted(ctx)
}

// Canceled is the default interrupted-attempt result. The host may still
// recover usage from its settlement worker during finalization.
func Canceled() Control {
	return Control{Decision: Cancel, Reason: "canceled", Error: context.Canceled, OmitUsage: true}
}

type run struct {
	Engine
	result    Result
	delivered bool
}

func (e Engine) Run(ctx context.Context) Result {
	r := run{Engine: e}
	limit := e.MaxIterations
	for i := 0; i < limit; i++ {
		control, extend := r.iteration(ctx, i)
		switch control.Decision {
		case Continue:
			if extend && limit-e.MaxIterations < e.MaxExtraIterations {
				limit++
			}
			continue
		case Finish, Silent, Ban, Cancel, Failure, ModelFailure, SettlementFailure, EmptyTruncation, Exhausted:
			r.result.Control = control
		default:
			r.result.Control = Control{Decision: Failure, Error: errors.New("invalid agent control decision")}
		}
		if r.result.OmitUsage {
			r.result.Usage = core.Usage{}
		}
		return r.result
	}
	r.result.Control = Control{Decision: Exhausted}
	return r.result
}

// Only policy retries can extend the budget. Truncation and ordinary tool
// continuations consume one iteration even when no executor ran.
func (r *run) iteration(ctx context.Context, i int) (Control, bool) {
	if r.canceled(ctx) {
		return Canceled(), false
	}
	req, stop := r.Hooks.Prepare(ctx, i)
	if stop.Decision != Continue {
		return stop, false
	}
	call := r.Model(ctx, i, req.Chat)
	if call.Control.Decision != Continue {
		return call.Control, false
	}
	if r.canceled(ctx) {
		return Canceled(), false
	}
	resp := call.Response
	if resp == nil {
		return Control{Decision: ModelFailure, Error: errors.New("provider returned no response")}, false
	}
	if u := resp.Usage; u != nil {
		r.result.Usage.PromptTokens += u.PromptTokens
		r.result.Usage.CompletionTokens += u.CompletionTokens
		r.result.Usage.TotalTokens += u.TotalTokens
	}
	calls := resp.Message.ToolCalls
	if call.SettlementError != nil && len(calls) > 0 {
		return Control{Decision: SettlementFailure, Error: call.SettlementError}, false
	}
	text, _ := resp.Message.Content.(string)
	if resp.OutputTruncated {
		if len(calls) > 0 {
			// Neither partial calls nor their provider state can be replayed.
			if strings.TrimSpace(text) != "" {
				r.Hooks.Append(core.ChatMessage{Role: core.RoleAssistant, Content: text}, "")
			}
			r.Hooks.Append(core.ChatMessage{Role: core.RoleUser, Content: "系统提示：上一条回复达到了模型输出长度上限，其中的工具调用可能不完整，本批调用均未执行。请缩小单次输出后重新调用。"}, "")
			return Control{}, false
		}
		if strings.TrimSpace(text) == "" {
			return Control{Decision: EmptyTruncation, Error: errors.New("model output reached the token limit before producing visible text")}, false
		}
	}
	// Keep the original response for final delivery, but never import trusted
	// transcript flags or a tool-result ID from a provider's assistant message.
	calls = slices.Clone(calls)
	r.Hooks.Append(core.ChatMessage{Role: resp.Message.Role, Content: resp.Message.Content,
		ProviderState: resp.Message.ProviderState, ToolCalls: calls}, "")
	if len(calls) > 0 {
		return r.batch(ctx, i, req.Tools, calls)
	}
	reply := r.Hooks.Reply(ctx, i, text)
	if reply.Decision == Finish {
		r.result.FinalMessage = &resp.Message
	}
	return reply, reply.Decision == Continue
}

const silentConflict = "工具调用冲突：stay_silent 必须单独调用，不能与其他工具同时使用；请重新选择要执行的动作"

func (r *run) batch(ctx context.Context, i int, tools ToolDispatcher, calls []core.ToolCall) (Control, bool) {
	if tools == nil {
		return Control{Decision: Failure, Error: errors.New("missing tool dispatcher")}, false
	}
	if !tools.Preflight(calls, r.delivered) {
		if r.delivered {
			return Control{Decision: Finish}, false
		}
		return Control{Decision: Silent}, false
	}
	if len(calls) > 1 {
		for _, call := range calls {
			if call.Function.Name == StaySilentToolName {
				for _, rejected := range calls {
					r.Hooks.Append(core.ChatMessage{Role: core.RoleTool, ToolCallID: rejected.ID, Content: silentConflict}, "")
				}
				return Control{}, r.Hooks.AfterBatch(i, silentConflict)
			}
		}
	}
	for len(calls) > 0 {
		if r.canceled(ctx) {
			return Canceled(), false
		}
		out := tools.Dispatch(ctx, calls)
		r.result.MemoryWritten = r.result.MemoryWritten || out.MemoryWritten
		r.delivered = r.delivered || out.ReplyDelivered
		if out.Control.Decision != Continue {
			return out.Control, false
		}
		if len(out.Replies) == 0 || len(out.Replies) > len(calls) {
			return Control{Decision: Failure, Error: errors.New("invalid tool reply count")}, false
		}
		for j, reply := range out.Replies {
			r.Hooks.Append(core.ChatMessage{Role: core.RoleTool, ToolCallID: calls[j].ID, Content: reply.Content}, reply.HistoryRefID)
		}
		calls = calls[len(out.Replies):]
	}
	if r.delivered && !r.ContinueAfterDelivery {
		return Control{Decision: Finish}, false
	}
	return Control{}, r.Hooks.AfterBatch(i, "")
}
