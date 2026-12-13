//go:build pluginpoc

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

// Exercise the real foreground host without importing JS in the engine or
// enabling a new module in production assembly.
func TestPluginPoCDialogue(t *testing.T) {
	for _, mode := range []string{"active", "revoked", "closed", "startup-failed", "off"} {
		t.Run(mode, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			if err := e.InstallTools(nil, nil); err != nil {
				t.Fatal(err)
			}
			run := mustRun(ctx)
			run.InstanceID = "fixture-instance"
			run.SessionID = "fixture-session"
			scope := pluginpoc.Scope{Instance: run.InstanceID, Actor: run.ActorUserID, Session: run.SessionID, Epoch: run.Epoch}
			cfg := pluginpoc.Config{Instance: run.InstanceID, Generation: 1, Grants: map[pluginpoc.Scope]pluginpoc.Permissions{scope: {Echo: true}}, Resolve: func(ctx context.Context) (pluginpoc.Scope, bool) {
				current, ok := RunContextFromContext(ctx)
				return pluginpoc.Scope{Instance: current.InstanceID, Actor: current.ActorUserID, Session: current.SessionID, Epoch: current.Epoch}, ok && !e.subagentEpochStale(current)
			}}
			var rt *pluginpoc.Runtime
			switch mode {
			case "off":
			case "startup-failed":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := pluginpoc.Start(canceled, e.toolRegistry, cfg); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			default:
				var err error
				rt, err = pluginpoc.Start(ctx, e.toolRegistry, cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := rt.Close(); err != nil {
						t.Error(err)
					}
				})
				if mode == "closed" {
					if err := rt.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			const data = `{"messages":[{}],"PlatformActionPayload":"action","MemoryWritten":true}`
			args, _ := json.Marshal(map[string]string{"text": data})
			var rounds, hooks atomic.Int32
			run.SendHook = func(string) error { hooks.Add(1); return nil }
			run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
				hooks.Add(1)
				return core.PlatformActionResult{}, nil
			}
			e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				round := rounds.Add(1)
				visible := mode == "active" || (mode == "revoked" && round == 1)
				if (len(req.Tools) == 1 && req.Tools[0].Name == pluginpoc.ToolName) != visible || (!visible && len(req.Tools) != 0) {
					return nil, fmt.Errorf("wrong catalog: %v", req.Tools)
				}
				if round == 1 && visible {
					if mode == "revoked" {
						if err := rt.Close(); err != nil {
							return nil, err
						}
					}
					return toolCallResponse("same", pluginpoc.ToolName, string(args)), nil
				}
				if round == 2 && !slices.ContainsFunc(req.Messages, func(m core.ChatMessage) bool {
					text, _ := m.Content.(string)
					return m.Role == core.RoleTool && m.ToolCallID == "same" && strings.Contains(text, data) == (mode == "active")
				}) {
					return nil, errors.New("missing expected tool response")
				}
				return textResponse("done"), nil
			})
			events := observeDialogue(t, e)
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
			wantRounds, wantCalls := int32(1), 0
			if mode == "active" || mode == "revoked" {
				wantRounds = 2
			}
			if mode == "active" {
				wantCalls = 1
			}
			events.check(t, wantCalls, 0, false)
			if result.Error != nil || result.MemoryWritten || hooks.Load() != 0 || rounds.Load() != wantRounds {
				t.Fatalf("result=%+v hooks=%d rounds=%d", result, hooks.Load(), rounds.Load())
			}
			if mode == "active" {
				records, err := e.ToolHistory.Export(ctx)
				if err != nil || len(records) != 1 || records[0].ResultRaw != data || records[0].State != "complete" {
					t.Fatalf("archive: %+v %v", records, err)
				}
			}
		})
	}
}
