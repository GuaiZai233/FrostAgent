package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type turnModelSession struct {
	modelservice.Session
	model string
	calls atomic.Int32
}

func (*turnModelSession) CatalogRevision() int64 { return 1 }

func (s *turnModelSession) Resolve(context.Context, modelservice.Workload, modelservice.Scope) (modelservice.Target, error) {
	return modelservice.Target{UpstreamModel: s.model, Capabilities: []string{"text"}}, nil
}

func (s *turnModelSession) Chat(_ context.Context, _ modelservice.Workload, req core.ChatRequest, _ time.Duration, _ func(context.Context, string) error) (*core.ChatResponse, error) {
	s.calls.Add(1)
	if req.Model != s.model {
		return nil, fmt.Errorf("model request uses %q, resolved snapshot uses %q", req.Model, s.model)
	}
	return textResponse(s.model), nil
}

func TestModelTurnRejectsReplacementBetweenResolveAndChat(t *testing.T) {
	for _, tc := range []struct {
		name     string
		workload modelservice.Workload
		run      func(context.Context, *Engine) (string, bool)
	}{
		{"dialogue", modelservice.WorkloadDialogue, func(ctx context.Context, e *Engine) (string, bool) {
			r := e.runLoopWithResult(ctx, []ChatMessage{{Role: "user", Content: "test"}})
			return r.Content, !r.LLMFailed && r.Error == nil
		}},
		{"subagent", modelservice.WorkloadSubagent, func(ctx context.Context, e *Engine) (string, bool) {
			r, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "test"})
			return r.Report, err == nil && r.Status == SubagentStatusOK
		}},
		{"scheduled", modelservice.WorkloadDialogue, func(ctx context.Context, e *Engine) (string, bool) {
			r, err := e.RunScheduledAgent(ctx, ScheduledAgentInput{TaskID: "fixture-task", Instruction: "test", Preview: true})
			return r.Output, err == nil
		}},
		{"private compaction", modelservice.WorkloadGroupCompact, func(_ context.Context, e *Engine) (string, bool) {
			e.GroupCompactor = NewGroupCompactor(e.Provider, nil, "compact-model", 2, time.Hour)
			session := &SessionContext{ConversationID: "private:fixture-member"}
			addPrivateTurn(session, "old topic")
			addPrivateTurn(session, "current topic")
			snap, err := session.SnapshotPrivateCompact()
			if err != nil {
				return err.Error(), false
			}
			err = e.CompactPrivateSnapshot(session, snap, modelservice.Scope{Platform: "telegram"})
			return session.PrivateRunningSummary(), err == nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			life := pluginlife.New(ctx, nil)
			t.Cleanup(func() {
				if err := life.Close(); err != nil {
					t.Error(err)
				}
			})
			previous := &turnModelSession{model: "previous-model"}
			current := &turnModelSession{model: "current-model"}
			provider := func(id string, session *turnModelSession) pluginlife.Definition {
				return pluginlife.Definition{
					ID: id, Source: pluginlife.Native, Version: "test", ProvidesServices: []string{modelservice.Name},
					Activate: func(_ context.Context, run *pluginlife.Run) error {
						return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return session, nil })
					},
				}
			}
			if err := life.Register(ctx, provider("previous", previous), true); err != nil {
				t.Fatal(err)
			}
			var models *modelservice.Client
			if err := life.Register(ctx, pluginlife.Definition{
				ID: "test-consumer", Source: pluginlife.Native, Version: "test", OptionalServices: []string{modelservice.Name},
				Activate: func(_ context.Context, run *pluginlife.Run) error {
					models = modelservice.ForRun(run)
					return nil
				},
			}, true); err != nil {
				t.Fatal(err)
			}
			modelProvider := models.Provider(tc.workload, time.Second)
			var callErr error
			chat := injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if err := life.Disable("previous"); err != nil {
					return nil, err
				}
				if err := life.Register(ctx, provider("current", current), true); err != nil {
					return nil, err
				}
				if req.Model != previous.model {
					t.Errorf("first turn selected %q, want %q", req.Model, previous.model)
				}
				var response *core.ChatResponse
				response, callErr = modelProvider.Chat(ctx, req)
				return response, callErr
			})
			engine, _ := newSubagentTestEngine(chat, nil)
			engine.Models, engine.Provider = models, chat
			_, ok := tc.run(ctx, engine)
			if ok || !errors.Is(callErr, pluginlife.ErrRetired) || previous.calls.Load() != 0 || current.calls.Load() != 0 {
				t.Fatalf("old turn contacted a provider: error=%v old calls=%d new calls=%d", callErr, previous.calls.Load(), current.calls.Load())
			}
			engine.Provider, engine.SubagentProvider = modelProvider, modelProvider
			if got, ok := tc.run(ctx, engine); !ok || got != current.model || current.calls.Load() != 1 {
				t.Fatalf("new turn got %q, called replacement %d times", got, current.calls.Load())
			}
		})
	}
}
