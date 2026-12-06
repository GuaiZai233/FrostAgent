package subagent_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type legacyProvider func(core.ChatRequest) (*core.ChatResponse, error)

func (f legacyProvider) Chat(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	return f(req)
}

func TestLegacyCoderAPI(t *testing.T) {
	var finish subagent.MessageType = subagent.MsgFinish
	msg := subagent.Message{Sender: "parent", Receiver: "Coder", SessionID: "test", Payload: "question"}
	if subagent.MsgPrompt != 0 || finish != 1 {
		t.Fatal("legacy message type values changed")
	}
	route := core.RouteContext{Platform: "test"}
	errUpstream := errors.New("test provider unavailable")
	for _, tc := range []struct {
		content any
		want    string
		err     error
	}{{"answer", "answer", nil}, {[]string{"part"}, `["part"]`, nil}, {nil, "", errUpstream}} {
		called := 0
		provider := legacyProvider(func(req core.ChatRequest) (*core.ChatResponse, error) {
			called++
			if req.Route != route || len(req.Tools) != 0 || len(req.Messages) != 2 || req.Messages[0].Role != core.RoleSystem || req.Messages[0].Content != subagent.CoderPrompt || req.Messages[1].Role != core.RoleUser || req.Messages[1].Content != msg.Payload {
				t.Fatalf("unexpected legacy request: %+v", req)
			}
			return &core.ChatResponse{Message: core.ChatMessage{Content: tc.content}}, tc.err
		})
		got, err := subagent.CallCoder(context.Background(), provider, route, msg.Payload)
		if called != 1 || got != tc.want || !errors.Is(err, tc.err) {
			t.Fatalf("got %q, %v in %d calls; want %q, %v in one call", got, err, called, tc.want, tc.err)
		}
	}
}
