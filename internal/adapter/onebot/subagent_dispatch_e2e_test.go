package onebot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

// Exercise the real tool and OneBot's private-message injection path. A stays
// blocked through a second message, B's independent wake, and B's visible reply.
func TestSubagentDispatchWhileAnotherChildIsRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	startedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	finishedB := make(chan struct{}, 1)
	accepted := make(chan string, 2)
	releaseSecondTurn := make(chan struct{})
	answer := func(text string) (*core.ChatResponse, error) {
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: text}}, nil
	}
	engine := newTestEngine(runtimeInjectionProvider(func(callCtx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		text, _ := last.Content.(string)
		if last.Role == core.RoleUser {
			var task string
			switch {
			case strings.Contains(text, "delegate-first"):
				task = "child-alpha"
			case strings.Contains(text, "delegate-second"):
				task = "child-beta"
			default:
				return nil, fmt.Errorf("unexpected user input %q", text)
			}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
				ID: task, Type: "function", Function: core.ToolCallFunction{Name: llm.SubagentToolName, Arguments: fmt.Sprintf(`{"tasks":[{"agent":"Coder","task":%q}]}`, task)},
			}}}}, nil
		}
		if last.Role != core.RoleTool {
			return nil, fmt.Errorf("expected a tool event, got %s", last.Role)
		}
		var event struct {
			Accepted []llm.SubagentTicket `json:"accepted"`
			TaskID   string               `json:"task_id"`
			Result   llm.SubagentReport   `json:"result"`
		}
		if err := json.Unmarshal([]byte(text), &event); err != nil {
			return nil, err
		}
		if len(event.Accepted) == 1 {
			accepted <- event.Accepted[0].TaskID
			if last.ToolCallID == "child-alpha" {
				// Only the next private message can supersede this dialogue.
				select {
				case <-callCtx.Done():
					return nil, callCtx.Err()
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			select {
			case <-releaseSecondTurn:
				return answer("second-turn-ready")
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		}
		if event.TaskID == "" || event.Result.Status != llm.SubagentStatusOK || event.Result.RunID == event.TaskID || event.Result.RunID == "" {
			return nil, fmt.Errorf("invalid completion event: %s", text)
		}
		var warned bool
		for _, msg := range req.Messages {
			if msg.Role == core.RoleSystem && msg.Content == security.MediumRiskWarningNotice {
				warned = true
			}
		}
		if !warned || strings.Contains(text, security.MediumRiskWarningNotice) {
			return nil, fmt.Errorf("missing trusted report warning or warning embedded in tool data")
		}
		call := req.Messages[len(req.Messages)-2]
		var args struct {
			Tasks []struct{ Agent, Task string }
		}
		if !call.SyntheticToolCall || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != event.TaskID ||
			json.Unmarshal([]byte(call.ToolCalls[0].Function.Arguments), &args) != nil || len(args.Tasks) != 1 || args.Tasks[0].Agent != "Coder" {
			return nil, fmt.Errorf("missing originating task for %s: %+v", event.TaskID, call)
		}
		return answer(args.Tasks[0].Task + " " + event.Result.Report + " " + event.TaskID)
	}))
	engine.Scope = newTestScopeWithEnv(t, map[string]string{"ENABLE_PROACTIVE_REPLY": "false"})
	engine.Security = security.NewController(t.TempDir())
	engine.Security.SetMode(security.ControlModeAggressive)
	engine.Security.Watchdog.SetClassifier(&mockClassifier{fn: func(_ context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
		if input.Stage == security.StageToolResult && strings.Contains(input.Content, "verified") {
			return security.ClassificationResult{Category: security.RiskCategoryMaliciousExecution, RiskLevel: security.RiskLevelMedium}, nil
		}
		return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
	}})
	engine.SubagentProvider = runtimeInjectionProvider(func(childCtx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		prompt := fmt.Sprint(req.Messages[len(req.Messages)-1].Content)
		switch {
		case strings.Contains(prompt, "child-alpha"):
			startedA <- struct{}{}
			select {
			case <-releaseA:
				return answer("verified")
			case <-childCtx.Done():
				return nil, childCtx.Err()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case strings.Contains(prompt, "child-beta"):
			finishedB <- struct{}{}
			return answer("verified")
		default:
			return nil, fmt.Errorf("unexpected child prompt %q", prompt)
		}
	})
	engine.ToolRegistry[llm.SubagentToolName] = tools.SubAgentTool(engine)
	srv, url := startReplyWSTestServer(t, engine)
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer cancel() // Release providers before closing the transport on test failure.
	send := func(id int32, input string) {
		t.Helper()
		raw, err := json.Marshal([]map[string]any{{"type": "text", "data": map[string]string{"text": input}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteJSON(model.OneBotEvent{SelfID: 99, UserID: 11, MessageID: id, PostType: "message", MessageType: "private", Message: raw}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	ticket := func() string {
		t.Helper()
		select {
		case id := <-accepted:
			return id
		case <-ctx.Done():
			t.Fatal("main agent did not receive admission ticket")
			return ""
		}
	}
	expectReply := func(want string) {
		t.Helper()
		action := readPokeSendAndAck(t, conn)
		if got := fmt.Sprint(action.Params); action.Action != "send_private_msg" || !strings.Contains(got, want) {
			t.Fatalf("expected private reply containing %q, got %+v", want, action)
		}
	}
	send(1, "delegate-first")
	idA := ticket()
	wait(startedA, "A to start")
	send(2, "delegate-second")
	idB := ticket()
	wait(finishedB, "B to run while A and the main dialogue are busy")
	close(releaseSecondTurn)
	expectReply("second-turn-ready")
	expectReply("child-beta verified " + idB)
	close(releaseA)
	expectReply("child-alpha verified " + idA)
}
