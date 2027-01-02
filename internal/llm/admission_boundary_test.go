package llm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type admissionTool struct {
	injectionTool
	available func()
}

func (a admissionTool) IsEnabledForContext(context.Context) bool { a.available(); return true }
func (a admissionTool) Parameters() map[string]any               { return map[string]any{"type": "object"} }
func (a admissionTool) ExecuteResult(_ context.Context, args string) (core.ToolExecutionResult, error) {
	text, err := a.Execute(args)
	result := core.ToolExecutionResult{Content: text}
	if a.Name() == "send_message" {
		result.MessagePayload = text
	}
	return result, err
}

func TestModelAdmissionLastToolCheck(t *testing.T) {
	for _, stage := range []string{"execute", "send", "child"} {
		for _, change := range []string{"active", "locked", "retired"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				s := &admissionSession{caps: []string{"text", "tools"}}
				models, graph := admissionModels(t, s)
				e, _ := newSubagentTestEngine(models.Subagent(), new(recordingSandbox))
				e.Security = security.NewController(t.TempDir())
				e.Models, e.Provider, e.MaxIterations = models, models.Dialogue(time.Second), 1
				ledger := trackForward(t, e, nil)
				var runs, sends, checks atomic.Int32
				run := RunContext{SessionID: "fixture", ActorPlatform: "fixture", ActorUserID: "actor", Billing: ledger.state, SendHook: func(string) error { sends.Add(1); return nil }}
				name := "probe"
				if stage == "send" {
					name = "send_message"
				}
				if stage == "child" {
					name = subagent.ToolReadFile
				}
				s.respond = func(out *core.ChatResponse) {
					if s.calls.Load() == 1 {
						out.Message = toolCallResponse("call", name, `{}`).Message
					}
				}
				// The child checks availability before and after review, after the
				// archive and twice in execution admission. Pause at its last check.
				at := map[string]int32{"execute": 1, "send": 2, "child": 5}[stage]
				tool := admissionTool{injectionTool{name, func() (string, error) { runs.Add(1); return `{"messages":[{"type":"text","text":"fixture"}]}`, nil }}, func() {
					if s.calls.Load() != 1 || checks.Add(1) != at {
						return
					}
					if ledger.commits.Load() != 1 || sends.Load() != 0 || (runs.Load() != 0) != (stage == "send") {
						t.Error("unexpected admission order")
					}
					switch change {
					case "locked":
						if err := e.Security.Access.Lock(runActor(run), "test"); err != nil {
							t.Error(err)
						}
					case "retired":
						if err := graph.Disable("fixture-provider"); err != nil {
							t.Error(err)
						}
					}
				}}
				if stage == "child" {
					if err := e.InstallTools(nil, []ToolExecutor{tool}); err != nil {
						t.Fatal(err)
					}
					if _, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "fixture"}); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := e.InstallTools([]ToolExecutor{tool}, nil); err != nil {
						t.Fatal(err)
					}
					e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, run)
				}
				wantRuns, wantSends, wantCommits := int32(0), int32(0), int32(1)
				if change == "active" || stage == "send" {
					wantRuns = 1
				}
				if change == "active" && stage == "send" {
					wantSends = 1
				}
				if change == "active" && stage == "child" {
					wantCommits = 2
				}
				if checks.Load() < at || runs.Load() != wantRuns || sends.Load() != wantSends || ledger.commits.Load() != wantCommits || ledger.state.Usage().TotalTokens != int(wantCommits)*3 {
					t.Errorf("checks=%d executed=%d sent=%d commits=%d", checks.Load(), runs.Load(), sends.Load(), ledger.commits.Load())
				}
			})
		}
	}
}

func TestModelAdmissionInterruptedGuard(t *testing.T) {
	for _, kind := range []string{"native", "public"} {
		for _, stage := range []string{"initial", "handoff"} {
			t.Run(kind+"/"+stage, func(t *testing.T) {
				s := new(admissionSession)
				models, _ := admissionModels(t, s)
				base := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
				ctx, cancel := context.WithCancel(base)
				defer cancel()
				var p core.LLMProvider = models.Dialogue(5 * time.Second)
				if kind == "native" {
					p = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
						s.calls.Add(1)
						return &core.ChatResponse{Usage: &core.Usage{TotalTokens: 3}}, nil
					})
				}
				e := new(Engine)
				l := trackForward(t, e, nil)
				req := core.ChatRequest{Model: s.model}
				first, err := e.Billing().Prepare(ctx, l.state, p, req, "first")
				if err != nil {
					t.Fatal(err)
				}
				entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
				resume := sync.OnceFunc(func() { close(release) })
				defer resume()
				var checks atomic.Int32
				done := make(chan error, 1)
				go func() {
					out, err, _ := first.Chat(func(context.Context) bool {
						// The delivery worker checks once after commit, then the
						// waiting caller checks before accepting the result.
						if stage == "initial" || l.commits.Load() > 0 && checks.Add(1) == 2 {
							close(entered)
							<-release
							close(exited)
						}
						return false
					})
					if out != nil {
						t.Error("canceled check delivered a response")
					}
					done <- err
				}()
				receiveInjection(t, entered)
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					var rejected *agentservice.RejectedResponse
					if stage == "handoff" && (!errors.As(err, &rejected) || rejected.Usage().TotalTokens != 3) {
						t.Error("lost completed usage")
					}
				case <-time.After(time.Second):
					t.Fatal("caller waited for the interruption check")
				}
				next, err := e.Billing().Prepare(base, l.state, p, req, "next")
				if err != nil {
					t.Fatal(err)
				}
				if out, err, commitErr := next.Chat(nil); err != nil || commitErr != nil || out == nil {
					t.Fatal(err, commitErr)
				}
				wait, stop := context.WithTimeout(t.Context(), time.Second)
				defer stop()
				if e.Billing().UnreportedReceipt(wait, l.state) == "" {
					t.Error("successor waited for the interruption check")
				}
				resume()
				receiveInjection(t, exited)
				calls := int32(1)
				if stage == "handoff" {
					calls = 2
				}
				if !l.state.Wait(t.Context()) || s.calls.Load() != calls || l.commits.Load() != calls || l.releases.Load() != 2-calls || l.state.Usage().TotalTokens != int(calls)*3 {
					t.Error("incorrect usage or charges")
				}
			})
		}
	}
}

func TestModelAdmissionAbandonedGuard(t *testing.T) {
	for _, kind := range []string{"native", "public", "forward"} {
		for _, stage := range []string{"reserve", "dispatch", "forward"} {
			if stage == "forward" && kind != "forward" {
				continue
			}
			t.Run(kind+"/"+stage, func(t *testing.T) {
				s := new(admissionSession)
				models, _ := admissionModels(t, s)
				base := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
				ctx, cancel := context.WithCancel(base)
				defer cancel()
				var provider core.LLMProvider = models.Dialogue(5 * time.Second)
				switch kind {
				case "native":
					provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
						s.calls.Add(1)
						return &core.ChatResponse{Usage: &core.Usage{TotalTokens: 3}}, nil
					})
				case "forward":
					provider = injectionProvider(provider.Chat)
				}
				e := new(Engine)
				l := trackForward(t, e, nil)
				req := core.ChatRequest{Model: s.model}
				entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
				resume := sync.OnceFunc(func() { close(release) })
				defer resume()
				var n atomic.Int32
				at := map[string]int32{"reserve": 1, "dispatch": 2, "forward": 3}[stage]
				result := make(chan error, 1)
				go func() {
					call, err := e.Billing().PrepareWithAccess(ctx, l.state, provider, req, "old", func(context.Context) error {
						if n.Add(1) == at {
							close(entered)
							<-release
							close(exited)
						}
						return nil
					})
					if err == nil {
						_, err, _ = call.Chat(nil)
					}
					result <- err
				}()
				receiveInjection(t, entered)
				cancel()
				if err := receiveInjection(t, result); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				next, err := e.Billing().Prepare(base, l.state, provider, req, "next")
				if err != nil {
					t.Fatal(err)
				}
				if out, err, commitErr := next.Chat(nil); err != nil || commitErr != nil || out == nil {
					t.Fatal(err, commitErr)
				}
				wait, stop := context.WithTimeout(t.Context(), time.Second)
				defer stop()
				wantRelease := int32(1)
				if stage == "reserve" {
					wantRelease = 0
				}
				if e.Billing().UnreportedReceipt(wait, l.state) == "" || l.releases.Load() != wantRelease {
					t.Error("receipt or unused hold still waiting for canceled guard")
				}
				resume()
				receiveInjection(t, exited)
				if !l.state.Wait(t.Context()) || s.calls.Load() != 1 || l.holds.Load() != 1+wantRelease || l.commits.Load() != 1 || l.releases.Load() != wantRelease || l.state.Usage().TotalTokens != 3 {
					t.Error("late guard changed settlement")
				}
			})
		}
	}
}
