package onebot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

func TestOneBotSubagentCompletionOwnsItsReceipt(t *testing.T) {
	service, state := mockAlcyoneBillingServer(t)
	defer service.Close()
	engine := newTestEngine(runtimeInjectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		var resp *core.ChatResponse
		var prompt int
		switch {
		case last.Role == core.RoleUser:
			resp, _ = subagentFixtureDelegate()
			prompt = 11
		case last.ToolCallID == "original-delegation":
			resp, _ = subagentFixtureAnswer("parent-ack")
			prompt = 22
		case last.Role == core.RoleTool:
			resp, _ = subagentFixtureAnswer("child-wake")
			prompt = 44
		default:
			return nil, fmt.Errorf("unexpected last message role %q", last.Role)
		}
		resp.Usage = &core.Usage{PromptTokens: prompt, CompletionTokens: 1, TotalTokens: prompt + 1}
		return resp, nil
	}))
	engine.SubagentProvider = runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		resp, _ := subagentFixtureAnswer("verified")
		resp.Usage = &core.Usage{PromptTokens: 33, CompletionTokens: 2, TotalTokens: 35}
		return resp, nil
	})
	engine.ToolRegistry[llm.SubagentToolName] = tools.SubAgentTool(engine)
	engine.BillingClient = billing.NewClient(service.URL, "fixture-token", 3*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, MaxOutputTokens: 100, Timeout: 3 * time.Second, SafetyMultiplier: 1.2}
	srv, url := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sendSubagentFixtureMessage(t, conn, 1, "delegate a task")
	for _, want := range []struct{ body, usage string }{{"parent-ack", "输入: 33, 输出: 2"}, {"child-wake", "输入: 77, 输出: 3"}} {
		action := readPokeSendAndAck(t, conn)
		text := fmt.Sprint(action.Params)
		if !strings.Contains(text, want.body) || strings.Count(text, want.usage) != 1 {
			t.Fatalf("want %q and its separate receipt %q, got %s", want.body, want.usage, text)
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.commitCount != 4 || state.reserveCount != 4 || state.releaseCount != 0 {
		t.Fatalf("reservations=%d commits=%d releases=%d", state.reserveCount, state.commitCount, state.releaseCount)
	}
}
