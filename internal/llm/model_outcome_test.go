package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestModelAdmissionForwardOutcome(t *testing.T) {
	for _, mode := range []string{"revoked", "invalid", "invalid stream", "resolving", "failed", "stream failed", "local meter", "copy", "modified"} {
		t.Run(mode, func(t *testing.T) {
			e := &Engine{Security: security.NewController(t.TempDir())}
			ledger := trackForward(t, e, nil)
			actor := security.Principal{Platform: ledger.state.Platform, UserID: ledger.state.ExternalID}
			gate := agentservice.NewGate(e.Security, nil, actor, "fixture", "session", false)
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			ctx := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
			model := models.Dialogue(2 * time.Second)
			started, returned := make(chan struct{}), make(chan error, 1)
			var local modelservice.Settlement
			var wantErr error
			wantCalls, wantCommits := int32(1), int32(0)
			switch mode {
			case "revoked":
				wantCalls, wantErr = 0, security.ErrLocked
				s.resolve = func(context.Context) error { return e.Security.Access.Lock(actor, "revoked") }
			case "invalid":
				wantCalls, wantErr = 0, pluginlife.ErrRetired
			case "invalid stream":
				wantCalls, wantErr = 0, pluginlife.ErrOperation
			case "resolving":
				wantCalls = 0
				s.resolve = func(c context.Context) error { close(started); <-c.Done(); return c.Err() }
			case "failed", "stream failed":
				s.chatErr, wantErr = modelservice.ErrTemporary, modelservice.ErrTemporary
			case "local meter":
				wantCommits, wantErr = 1, errors.New("postprocessing failed")
			default:
				wantCommits = 1
			}
			adapter := injectionProvider(func(c context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if mode == "resolving" {
					go func() { _, err := model.Chat(c, req); returned <- err }()
					<-started
					return textResponse("cached"), nil
				}
				if mode == "invalid" {
					req.MaxTokens++
				}
				var out *core.ChatResponse
				var err error
				if mode == "invalid stream" {
					out, err = model.Stream(c, req, nil)
				} else if mode == "stream failed" {
					out, err = model.Stream(c, req, func(context.Context, string) error { return nil })
				} else {
					out, err = model.Chat(local.WithContext(c), req)
				}
				if mode == "revoked" {
					if !errors.Is(err, security.ErrLocked) {
						t.Errorf("lock cause lost: %v", err)
					}
					if err := e.Security.Access.Unlock(actor); err != nil {
						t.Error(err)
					}
				}
				if err != nil {
					return textResponse("cached"), nil
				}
				switch mode {
				case "local meter":
					return nil, wantErr
				case "copy":
					return &core.ChatResponse{Message: out.Message}, nil
				case "modified":
					out.Usage.TotalTokens = 99
				}
				return out, nil
			})
			call, err := e.Billing().PrepareWithAccess(ctx, ledger.state, adapter, core.ChatRequest{Model: s.model}, "fixture", gate.CheckAccess)
			if err != nil {
				t.Fatal(err)
			}
			var admission agentservice.ModelAdmission
			out, err, commitErr := call.ChatWithAdmission(nil, &admission)
			if mode == "resolving" && receiveInjection(t, returned) == nil {
				t.Fatal("late forward succeeded")
			}
			if mode == "copy" || mode == "modified" {
				if err != nil || out == nil || out.Usage == nil || out.Usage.TotalTokens != 3 {
					t.Errorf("lost service counts: %v %v", out, err)
				}
			} else if out != nil || err == nil || wantErr != nil && !errors.Is(err, wantErr) {
				t.Errorf("forward result: out=%v err=%v", out, err)
			}
			if mode == "local meter" {
				u, ok := local.Completed(nil, err)
				var rejected *agentservice.RejectedResponse
				if !ok || u.TotalTokens != 3 || !errors.As(err, &rejected) || rejected.Usage().TotalTokens != 3 {
					t.Error("service usage missing from one of the two meters")
				}
			}
			wait, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if commitErr != nil || !ledger.state.Wait(wait) || ledger.holds.Load() != 1 || ledger.commits.Load() != wantCommits || ledger.releases.Load() != 1-wantCommits || ledger.state.Usage().TotalTokens != int(wantCommits)*3 || s.calls.Load() != wantCalls || admission.Close() != (wantCalls != 0) {
				t.Errorf("calls=%d commits=%d releases=%d usage=%v err=%v", s.calls.Load(), ledger.commits.Load(), ledger.releases.Load(), ledger.state.Usage(), commitErr)
			}
		})
	}
}

func TestModelAdmissionReportAfterForward(t *testing.T) {
	for _, mode := range []string{"invalid request", "postprocess", "retired", "copy"} {
		for _, kind := range []string{"free dialogue", "free subagent", "billed subagent"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				s := new(admissionSession)
				models, life := admissionModels(t, s)
				e, _ := newSubagentTestEngine(models.Subagent(), nil)
				e.Models = models
				run := RunContext{ActorPlatform: "fixture", ActorUserID: "actor", SessionID: "session"}
				if kind == "billed subagent" {
					run.Billing = trackForward(t, e, nil).state
				}
				wrap := func(p core.LLMProvider) core.LLMProvider {
					return injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
						if mode == "invalid request" {
							req.MaxTokens++
						}
						out, err := p.Chat(ctx, req)
						if err != nil {
							return nil, err
						}
						switch mode {
						case "retired":
							if err := life.Disable("fixture-provider"); err != nil {
								t.Error(err)
							}
							return nil, pluginlife.ErrRetired
						case "copy":
							return &core.ChatResponse{Message: out.Message}, nil
						default:
							return nil, errors.New("postprocessing failed")
						}
					})
				}
				e.Provider, e.SubagentProvider = wrap(models.Dialogue(time.Second)), wrap(models.Subagent())
				want := 1
				if mode == "invalid request" {
					want = 0
				}
				if kind == "free dialogue" {
					out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "input"}}, run)
					if out.Usage.TotalTokens != 3*want || (out.Error == nil) != (mode == "copy") || mode != "copy" && out.finalMessage != nil {
						t.Errorf("dialogue usage=%v err=%v", out.Usage, out.Error)
					}
				} else {
					out, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "task"})
					if err != nil || out.TotalTokens != 3*want || out.Iterations != want || mode != "copy" && strings.Contains(out.Report, s.model) {
						t.Errorf("report=%v err=%v", out, err)
					}
				}
				if int(s.calls.Load()) != want {
					t.Error("unexpected number of calls")
				}
			})
		}
	}
}
