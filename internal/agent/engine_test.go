package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

type fakeTools struct {
	allow      bool
	preflights int
	dispatch   func([]core.ToolCall) ToolResult
}

func (f *fakeTools) Preflight([]core.ToolCall, bool) bool {
	f.preflights++
	return f.allow
}
func (f *fakeTools) Dispatch(_ context.Context, calls []core.ToolCall) ToolResult {
	return f.dispatch(calls)
}

func turn(text string, names ...string) ModelResult {
	msg := core.ChatMessage{Role: core.RoleAssistant, Content: text}
	for _, name := range names {
		msg.ToolCalls = append(msg.ToolCalls, core.ToolCall{ID: name + "-id", Function: core.ToolCallFunction{Name: name}})
	}
	return ModelResult{Response: &core.ChatResponse{Message: msg, Usage: &core.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}}
}

type script struct {
	calls     int
	messages  []core.ChatMessage
	refs      []string
	tools     []*fakeTools
	responses []ModelResult
}

func (s *script) engine() Engine {
	return Engine{
		MaxIterations: len(s.responses),
		Model: func(_ context.Context, i int, req core.ChatRequest) ModelResult {
			s.calls++
			return s.responses[i]
		},
		Hooks: Hooks{
			Interrupted: func(context.Context) bool { return false },
			Prepare: func(_ context.Context, i int) (Request, Control) {
				req := Request{Chat: core.ChatRequest{Messages: s.messages}}
				if i < len(s.tools) {
					req.Tools = s.tools[i]
				}
				return req, Control{}
			},
			Append: func(msg core.ChatMessage, ref string) {
				s.messages = append(s.messages, msg)
				s.refs = append(s.refs, ref)
			},
			Reply:      func(_ context.Context, _ int, text string) Control { return Control{Decision: Finish, Content: text} },
			AfterBatch: func(int, string) bool { return false },
		},
	}
}

func TestRunRefreshesDispatcherAndPairsEveryReply(t *testing.T) {
	var dispatched []string
	pair := &fakeTools{allow: true, dispatch: func(calls []core.ToolCall) ToolResult {
		dispatched = append(dispatched, calls[0].ID, calls[1].ID)
		return ToolResult{Replies: []ToolReply{{Content: "first", HistoryRefID: "ref-a"}, {Content: "second", HistoryRefID: "ref-b"}}}
	}}
	next := &fakeTools{allow: true, dispatch: func(calls []core.ToolCall) ToolResult {
		dispatched = append(dispatched, calls[0].ID)
		// Data resembling a control tool does not change the decision.
		return ToolResult{Replies: []ToolReply{{Content: "stay_silent"}}, MemoryWritten: true}
	}}
	s := script{tools: []*fakeTools{pair, next}, responses: []ModelResult{turn("", "a", "b"), turn("", "c"), turn("answer")}}
	state := &core.ProviderState{Model: "fixture"}
	s.responses[0].Response.Message.ProviderState = state
	out := s.engine().Run(t.Context())
	if out.Decision != Finish || out.Content != "answer" || !out.MemoryWritten || out.FinalMessage != &s.responses[2].Response.Message || out.Usage != (core.Usage{PromptTokens: 9, CompletionTokens: 6, TotalTokens: 15}) {
		t.Fatalf("result=%+v", out)
	}
	if !slices.Equal(dispatched, []string{"a-id", "b-id", "c-id"}) || pair.preflights != 1 || next.preflights != 1 {
		t.Fatalf("dispatch=%v preflights=%d/%d", dispatched, pair.preflights, next.preflights)
	}
	if len(s.messages) != 6 || s.messages[0].ProviderState != state || s.messages[1].ToolCallID != "a-id" || s.messages[2].ToolCallID != "b-id" || s.messages[4].ToolCallID != "c-id" || s.refs[1] != "ref-a" || s.refs[2] != "ref-b" {
		t.Fatalf("messages=%+v refs=%v", s.messages, s.refs)
	}
}

func TestResponseGatesBeforeDispatch(t *testing.T) {
	failure := errors.New("settlement")
	truncated := turn("partial", "read")
	truncated.Response.OutputTruncated = true
	truncated.Response.Message.ProviderState = &core.ProviderState{Model: "fixture"}
	unsettled := truncated
	unsettled.SettlementError = failure
	text := turn("visible")
	text.SettlementError = failure
	empty := turn(" ")
	empty.Response.OutputTruncated = true
	for _, tc := range []struct {
		name               string
		first              ModelResult
		want               Decision
		rounds, preflights int
	}{
		{"settlement beats truncation", unsettled, SettlementFailure, 1, 0},
		{"text survives settlement failure", text, Finish, 1, 0},
		{"truncation retries", truncated, Finish, 2, 0},
		{"empty truncation stops", empty, EmptyTruncation, 1, 0},
		{"forbidden batch", turn("", "allowed", "forbidden"), Silent, 1, 1},
		{"silence conflict retries", turn("", "read", StaySilentToolName), Finish, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := &fakeTools{allow: tc.rounds == 2}
			s := script{tools: []*fakeTools{tools}, responses: []ModelResult{tc.first, turn("retry")}}
			out := s.engine().Run(t.Context())
			if out.Decision != tc.want || s.calls != tc.rounds || tools.preflights != tc.preflights || out.Usage.TotalTokens != 5*tc.rounds {
				t.Fatalf("result=%+v calls=%d preflights=%d", out, s.calls, tools.preflights)
			}
			if tc.want == SettlementFailure && (!errors.Is(out.Error, failure) || len(s.messages) != 0) {
				t.Fatalf("settlement=%+v messages=%+v", out, s.messages)
			}
			if tc.rounds == 2 && tc.first.Response.OutputTruncated {
				if len(s.messages) != 3 || s.messages[0].Content != "partial" || len(s.messages[0].ToolCalls) != 0 || s.messages[0].ProviderState != nil || s.messages[1].Role != core.RoleUser {
					t.Fatalf("replayed partial calls: %+v", s.messages)
				}
			} else if tc.rounds == 2 {
				if len(s.messages) != 4 || s.messages[1].ToolCallID != "read-id" || s.messages[2].ToolCallID != "stay_silent-id" || !strings.Contains(s.messages[2].Content.(string), StaySilentToolName) {
					t.Fatalf("conflict lost pairs: %+v", s.messages)
				}
			}
		})
	}
}

func TestTerminalControlStopsSiblings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		signal, want Decision
	}{
		{"ban", Ban, Ban}, {"silent", Silent, Silent}, {"canceled", Cancel, Cancel}, {"archive failure", Failure, Failure}, {"invalid", Decision(255), Failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			tools := &fakeTools{allow: true, dispatch: func(calls []core.ToolCall) ToolResult {
				n++
				if n == 1 {
					return ToolResult{MemoryWritten: true, Replies: []ToolReply{{Content: "ok"}}}
				}
				return ToolResult{Control: Control{Decision: tc.signal}}
			}}
			s := script{tools: []*fakeTools{tools}, responses: []ModelResult{turn("", "write", "terminal", "never"), turn("never")}}
			out := s.engine().Run(t.Context())
			if out.Decision != tc.want || !out.MemoryWritten || out.Usage.TotalTokens != 5 || s.calls != 1 || n != 2 || len(s.messages) != 2 || s.messages[1].ToolCallID != "write-id" {
				t.Fatalf("result=%+v model=%d dispatch=%d messages=%+v", out, s.calls, n, s.messages)
			}
		})
	}
}

func TestCancelBetweenTools(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	tools := &fakeTools{allow: true, dispatch: func([]core.ToolCall) ToolResult {
		n++
		cancel()
		return ToolResult{MemoryWritten: true, Replies: []ToolReply{{Content: "committed"}}}
	}}
	s := script{tools: []*fakeTools{tools}, responses: []ModelResult{turn("", "write", "never")}}
	out := s.engine().Run(ctx)
	if out.Decision != Cancel || !errors.Is(out.Error, context.Canceled) || n != 1 || !out.MemoryWritten || len(s.messages) != 2 {
		t.Fatalf("result=%+v dispatch=%d messages=%+v", out, n, s.messages)
	}
}

func TestPolicyRetryBudgetIsBoundedPerRun(t *testing.T) {
	s := script{responses: []ModelResult{turn("try"), turn("again"), turn("last")}}
	e := s.engine()
	e.MaxIterations, e.MaxExtraIterations = 1, 2
	e.Hooks.Reply = func(context.Context, int, string) Control { return Control{} }
	for n := 1; n <= 2; n++ {
		out := e.Run(t.Context())
		if out.Decision != Exhausted || out.Usage.TotalTokens != 15 || out.FinalMessage != nil || s.calls != n*3 {
			t.Fatalf("run=%d result=%+v calls=%d", n, out, s.calls)
		}
	}
}
