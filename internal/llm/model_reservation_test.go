package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestModelAdmissionReservedInput(t *testing.T) {
	for _, op := range []string{"chat", "stream"} {
		for _, change := range []string{"unchanged", "message", "media", "state", "tool", "schema", "during resolve"} {
			t.Run(op+"/"+change, func(t *testing.T) {
				e := new(Engine)
				ledger := trackForward(t, e, nil)
				s := new(admissionSession)
				models, _ := admissionModels(t, s)
				ctx := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
				model := models.Dialogue(time.Second)
				const exact = json.Number("9007199254740993")
				req := core.ChatRequest{Model: s.model, Messages: []core.ChatMessage{
					{Role: core.RoleAssistant, Content: "previous", ProviderState: &core.ProviderState{Content: json.RawMessage(`"old"`)}},
					{Role: core.RoleUser, Content: []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURL{URL: "fixture"}}}},
				}, Tools: []core.Tool{{Name: "probe", Parameters: map[string]any{"enum": []any{exact}}}}}
				adapter := injectionProvider(func(c context.Context, r core.ChatRequest) (*core.ChatResponse, error) {
					switch change {
					case "message":
						r.Messages = append(r.Messages, core.ChatMessage{Role: core.RoleSystem, Content: "extra"})
					case "media":
						r.Messages[1].Content.([]core.ContentPart)[0].ImageURL.URL = "changed"
					case "state":
						r.Messages[0].ProviderState.Content[1] = 'x'
					case "tool":
						r.Tools[0].Description = "extra"
					case "schema":
						r.Tools[0].Parameters["enum"].([]any)[0] = "changed"
					case "during resolve":
						s.resolve = func(context.Context) error {
							r.Messages[0].Content = "late change"
							r.Tools[0].Parameters["enum"].([]any)[0] = "late change"
							return nil
						}
					}
					if op == "stream" {
						return model.Stream(c, r, func(context.Context, string) error { return nil })
					}
					return model.Chat(c, r)
				})
				call, err := e.Billing().Prepare(ctx, ledger.state, adapter, req, "fixture")
				if err != nil {
					t.Fatal(err)
				}
				var step agentservice.ModelAdmission
				out, err, commitErr := call.ChatWithAdmission(nil, &step)
				if !ledger.state.Wait(t.Context()) || commitErr != nil || ledger.holds.Load() != 1 {
					t.Fatal("missing reservation", commitErr)
				}
				if change == "unchanged" || change == "during resolve" {
					if err != nil || out == nil || !step.Close() || s.calls.Load() != 1 || ledger.commits.Load() != 1 || ledger.releases.Load() != 0 {
						t.Fatal("valid forward failed", err)
					}
					got := s.last.Load()
					if got.Messages[0].Content != "previous" || got.Tools[0].Parameters["enum"].([]any)[0] != exact {
						t.Fatal("reserved input changed before dispatch")
					}
				} else if !errors.Is(err, pluginlife.ErrRetired) || out != nil || step.Close() || s.calls.Load() != 0 || ledger.commits.Load() != 0 || ledger.releases.Load() != 1 {
					t.Errorf("changed forward: calls=%d commits=%d releases=%d err=%v", s.calls.Load(), ledger.commits.Load(), ledger.releases.Load(), err)
				}
			})
		}
	}
}

func TestModelAdmissionInvalidBeforeHold(t *testing.T) {
	for _, mode := range []string{"schema", "message", "embedding", "empty"} {
		t.Run(mode, func(t *testing.T) {
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			e := new(Engine)
			ledger := trackForward(t, e, nil)
			req := core.ChatRequest{}
			w := modelservice.WorkloadDialogue
			switch mode {
			case "schema":
				req.Tools = []core.Tool{{Name: "fixture", Parameters: map[string]any{"enum": []int{1, 2}}}}
			case "message":
				req.Messages = []core.ChatMessage{{Role: core.RoleUser, Content: true}}
			case "embedding":
				w = modelservice.WorkloadEmbedding
			case "empty":
				w = ""
			}
			call, err := e.Billing().Prepare(t.Context(), ledger.state, models.Provider(w, time.Second), req, "fixture")
			call.Cancel()
			if !ledger.state.Wait(t.Context()) || !errors.Is(err, pluginlife.ErrOperation) || ledger.holds.Load() != 0 || s.calls.Load() != 0 || ledger.state.NextCall() != 0 {
				t.Errorf("invalid request: err=%v holds=%d", err, ledger.holds.Load())
			}
		})
	}
}

func TestModelAdmissionCancelFinalAccess(t *testing.T) {
	for _, kind := range []string{"native", "public", "wrapped"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := new(Engine)
			ledger := trackForward(t, e, nil)
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			ctx = models.WithSnapshot(ctx, models.Snapshot(ctx))
			var p core.LLMProvider = models.Dialogue(time.Second)
			switch kind {
			case "native":
				p = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
					return &core.ChatResponse{Usage: &core.Usage{TotalTokens: 3}}, nil
				})
			case "wrapped":
				p = injectionProvider(p.Chat)
			}
			entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			call, err := e.Billing().PrepareWithAccess(ctx, ledger.state, p, core.ChatRequest{Model: s.model}, "fixture", func(context.Context) error {
				if ledger.commits.Load() != 0 {
					close(entered)
					<-release
					close(exited)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				out, err, _ := call.Chat(nil)
				if out != nil {
					t.Error("delivered late result")
				}
				done <- err
			}()
			receiveInjection(t, entered)
			cancel()
			timer := time.AfterFunc(time.Second, resume)
			defer timer.Stop()
			var rejected *agentservice.RejectedResponse
			err = receiveInjection(t, done)
			if !errors.Is(err, context.Canceled) || !errors.As(err, &rejected) || rejected.Usage().TotalTokens != 3 {
				t.Error("missing single-call usage on cancellation", err)
			}
			if !ledger.state.Wait(t.Context()) || ledger.commits.Load() != 1 || ledger.releases.Load() != 0 || ledger.state.Usage().TotalTokens != 3 {
				t.Error("incorrect settlement")
			}
			if !timer.Stop() {
				t.Error("canceled caller or ledger waited for final guard")
			}
			resume()
			receiveInjection(t, exited)
		})
	}
}

func TestModelAdmissionTimeoutCommitting(t *testing.T) {
	s := new(admissionSession)
	models, _ := admissionModels(t, s)
	e, _ := newSubagentTestEngine(models.Subagent(), nil)
	e.Models = models
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	ledger := trackForward(t, e, func(n int32) {
		if n == 2 {
			close(entered)
			<-release
		}
	})
	run := RunContext{SessionID: "session", ActorPlatform: "fixture", ActorUserID: "actor", Billing: ledger.state}
	ctx := WithRunContext(t.Context(), run)
	if first, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "first"}); err != nil || first.TotalTokens != 3 {
		t.Fatal(first, err)
	}
	e.SubagentRunTimeout = 350 * time.Millisecond
	done := make(chan SubagentReport, 1)
	go func() {
		report, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "second"})
		if err != nil {
			t.Error(err)
		}
		done <- report
	}()
	receiveInjection(t, entered)
	report := receiveInjection(t, done)
	resume()
	if report.Status != SubagentStatusPartial || report.TotalTokens != 3 || report.Iterations != 1 || !ledger.state.Wait(t.Context()) || ledger.state.Usage().TotalTokens != 6 || ledger.commits.Load() != 2 || ledger.releases.Load() != 0 {
		t.Errorf("second report=%+v usage=%v", report, ledger.state.Usage())
	}
}
