//go:build plugins

package llm

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const policyImage = `{"messages":[{"type":"image","path":"/library/fixture","is_sticker":true}]}`

func policyNative(name, content, payload string) ToolExecutor {
	return recordedTool{ToolExecutor: newToggleTool(name), execute: func(context.Context) (core.ToolExecutionResult, error) {
		return core.ToolExecutionResult{Content: content, MessagePayload: payload}, nil
	}}
}

func policyRequest(pair bool) core.ChatMessage {
	var calls []core.ToolCall
	if pair {
		calls = append(calls, core.ToolCall{ID: "first", Type: "function", Function: core.ToolCallFunction{Name: "send_message", Arguments: `{}`}})
	}
	calls = append(calls, core.ToolCall{ID: "second", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: `{}`}})
	return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: calls}
}

func installPolicyFixture(t *testing.T, e *Engine, policy DialoguePolicy) toolruntime.Handle {
	t.Helper()
	e.DisableStickerProvider()
	r, resolve := e.StickerPluginHost()
	var send toolruntime.Handle
	var err error
	send, err = r.RegisterStickerAlias(toolruntime.Registration{
		Owner: toolruntime.Owner{Source: toolruntime.Plugin, ID: "sticker", Generation: 1},
		Tool: core.ToolBinding{Definition: core.Tool{Name: "send_sticker", Parameters: map[string]any{"type": "object"}}, Execute: func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
			if e.ToolHistory != nil {
				records, err := e.ToolHistory.Export(ctx)
				run, _ := resolve(ctx)
				if err != nil {
					return core.ToolExecutionResult{}, err
				}
				if run.TempChat == nil {
					var found bool
					for _, record := range records {
						if record.Tool == "send_sticker" && record.State == "running" && record.Restricted {
							found = true
						}
					}
					if !found {
						t.Error("execution before restricted running archive")
					}
				} else if len(records) != 0 {
					t.Error("temporary run created history")
				}
			}
			err := send.StageSticker(ctx, policyImage, func(context.Context) error { return nil })
			return core.ToolExecutionResult{Content: "prepared", MessagePayload: "untrusted", PlatformActionPayload: "untrusted"}, err
		}},
		Check: func(ctx context.Context) error {
			if _, ok := resolve(ctx); !ok {
				return toolruntime.ErrUnavailable
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.EnableStickerPlugin(send, "fixture instructions", policy); err != nil {
		t.Fatal(err)
	}
	return send
}

func TestPluginPolicyCheckedDeliveryAndHistory(t *testing.T) {
	for _, mode := range []string{"ack", "failure", "missing hook", "temporary", "pair", "revoked pair"} {
		t.Run(mode, func(t *testing.T) {
			e, ctx, _ := historyEngine(t)
			run := mustRun(ctx)
			if mode == "temporary" {
				run.TempChat = &TempChat{}
			}
			text := policyNative("send_message", "text", `{"messages":[{"type":"plain","text":"first"}]}`)
			if err := e.InstallTools([]ToolExecutor{text}, nil); err != nil {
				t.Fatal(err)
			}
			pair := strings.Contains(mode, "pair")
			var ack, attempts atomic.Int32
			h := installPolicyFixture(t, e, func(_ context.Context, event PolicyEvent) (PolicyDecision, error) {
				if event.Event == "ack" && event.Sticker {
					ack.Add(1)
				}
				return PolicyDecision{Pair: pair, Prompt: "fixture countdown"}, nil
			})
			p := &stickerActivityProvider{responses: []core.ChatMessage{policyRequest(pair)}}
			e.Provider = p
			run.SendHook = func(string) error { t.Error("unverified fallback"); return nil }
			if mode != "missing hook" {
				run.CheckedSendHook = func(payload string, gate func() error) error {
					attempts.Add(1)
					if !strings.Contains(payload, "/library/fixture") || strings.Contains(payload, "untrusted") || strings.Contains(payload, "first") != pair || ack.Load() != 0 {
						t.Errorf("incorrect staged payload or early ACK: %s", payload)
					}
					if mode == "revoked pair" {
						e.DisableStickerProvider()
						h.Dispose()
					}
					if err := gate(); err != nil {
						return err
					}
					if mode == "failure" {
						return context.DeadlineExceeded
					}
					return nil
				}
			}
			result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
			success := mode == "ack" || mode == "pair" || mode == "temporary"
			if result.Error != nil || result.Content != "done" || len(p.requests) != 2 || (ack.Load() == 1) != success || attempts.Load() > 1 || (attempts.Load() == 0) != (mode == "missing hook") {
				t.Fatalf("result=%+v ack=%d attempts=%d", result, ack.Load(), attempts.Load())
			}
			records, err := e.ToolHistory.Export(ctx)
			want := 1
			if pair {
				want = 2
			} else if mode == "temporary" {
				want = 0
			}
			if err != nil || len(records) != want {
				t.Fatalf("records=%v err=%v", records, err)
			}
			for _, record := range records {
				if record.State != "complete" || record.Restricted == success || strings.Contains(record.ModelResultRaw, "消息已发送") != success {
					t.Errorf("bad delivery outcome: %+v", record)
				}
			}
		})
	}
}

func TestPluginPolicyRetiredResponseRespectsPreparedPair(t *testing.T) {
	for _, due := range []bool{false, true} {
		t.Run(map[bool]string{false: "optional", true: "required"}[due], func(t *testing.T) {
			e := new(Engine)
			text := policyNative("send_message", "text", `{"messages":[{"type":"plain","text":"first"}]}`)
			if err := e.InstallTools([]ToolExecutor{text}, nil); err != nil {
				t.Fatal(err)
			}
			var retired atomic.Bool
			h := installPolicyFixture(t, e, func(_ context.Context, event PolicyEvent) (PolicyDecision, error) {
				if retired.Load() {
					t.Error("ran retired policy")
				}
				return PolicyDecision{Pair: due, Prompt: "transient countdown"}, nil
			})
			rounds := 0
			e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				rounds++
				if rounds == 1 {
					e.DisableStickerProvider()
					h.Dispose()
					retired.Store(true)
					return &core.ChatResponse{Message: policyRequest(true)}, nil
				}
				for _, tool := range req.Tools {
					if tool.Name == "send_sticker" || strings.Contains(tool.Description, "fixture instructions") {
						t.Error("retired tool or guidance survived")
					}
				}
				for _, msg := range req.Messages {
					if strings.Contains(contentToText(msg.Content), "transient countdown") {
						t.Error("retired prompt survived")
					}
				}
				return textResponse("done"), nil
			})
			var texts atomic.Int32
			run := RunContext{SendHook: func(string) error { texts.Add(1); return nil }}
			res := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
			if res.Error != nil || res.Content != "done" || rounds != 2 || (texts.Load() == 1) == due {
				t.Fatalf("due=%t texts=%d rounds=%d result=%+v", due, texts.Load(), rounds, res)
			}
		})
	}
}

func TestPluginPolicyRetiredReplyConsumesOnlyRequestedMarker(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		due, replace, retry bool
	}{
		{"disabled", "  " + ignoreEnforceStickerMarker + "\n", true, false, true},
		{"replaced", ignoreEnforceStickerMarker, true, true, true},
		{"ordinary", "ordinary reply", true, false, false},
		{"quoted", "about " + ignoreEnforceStickerMarker, true, true, false},
		{"unsolicited", ignoreEnforceStickerMarker, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{MaxIterations: 1}
			if err := e.InstallTools(nil, nil); err != nil {
				t.Fatal(err)
			}
			h := installPolicyFixture(t, e, func(_ context.Context, event PolicyEvent) (PolicyDecision, error) {
				if event.Event == "reply" {
					t.Error("retired provider received reply")
				}
				if tc.due {
					return PolicyDecision{Enforcing: true, Enforcement: stickerEnforcementPrompt}, nil
				}
				return PolicyDecision{}, nil
			})
			rounds := 0
			e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				rounds++
				if rounds == 1 {
					if (req.Messages[len(req.Messages)-1].Content == stickerEnforcementPrompt) != tc.due {
						t.Fatal("unexpected request guidance")
					}
					e.DisableStickerProvider()
					h.Dispose()
					if tc.replace {
						installPolicyFixture(t, e, func(_ context.Context, event PolicyEvent) (PolicyDecision, error) {
							if event.Marker || event.Enforcing || event.Attempts != 0 {
								t.Errorf("replacement inherited old decision: %+v", event)
							}
							return PolicyDecision{}, nil
						})
					}
					return textResponse(tc.text), nil
				}
				if !tc.replace {
					assertNoStickerConstraint(t, req)
				}
				for _, m := range req.Messages {
					if strings.Contains(contentToText(m.Content), ignoreEnforceStickerMarker) || m.Role == core.RoleTool || len(m.ToolCalls) != 0 {
						t.Errorf("retired marker or acknowledgement survived: %+v", m)
					}
				}
				return textResponse("done"), nil
			})
			res := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, RunContext{Turn: &SessionTurn{}})
			want, calls := tc.text, 1
			if tc.retry {
				want, calls = "done", 2
				for _, m := range res.Transcript {
					if strings.Contains(contentToText(m.Content), ignoreEnforceStickerMarker) || m.policySynthetic {
						t.Errorf("retired marker recorded: %+v", m)
					}
				}
			}
			if res.Error != nil || res.Content != want || res.FinalMessage == nil || res.FinalMessage.Content != want || rounds != calls {
				t.Fatalf("rounds=%d result=%+v", rounds, res)
			}
		})
	}
}

func TestPluginPolicyNotesRetireWithoutBreakingToolPairs(t *testing.T) {
	e := new(Engine)
	if err := e.InstallTools([]ToolExecutor{policyNative("send_message", "text", `{"messages":[{"type":"plain","text":"first"}]}`)}, nil); err != nil {
		t.Fatal(err)
	}
	h := installPolicyFixture(t, e, func(_ context.Context, event PolicyEvent) (PolicyDecision, error) {
		switch event.Event {
		case "delivery":
			return PolicyDecision{Block: "retired block"}, nil
		case "batch":
			return PolicyDecision{Retry: true, Reply: "retired forgiveness"}, nil
		default:
			return PolicyDecision{Prompt: "retired prompt"}, nil
		}
	})
	rounds := 0
	e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		rounds++
		if rounds == 1 {
			return toolCallResponse("ordinary", "send_message", "{}"), nil
		}
		var block, forgive, reply, synthetic bool
		for _, m := range req.Messages {
			if m.ToolCallID == "ordinary" {
				reply = true
				block = m.Content == "retired block"
			}
			if m.Content == "retired forgiveness" {
				forgive = true
			}
			for _, call := range m.ToolCalls {
				if call.Function.Name == "ignore_enforce_sticker" {
					synthetic = true
				}
			}
		}
		if !reply || block != (rounds == 2) || forgive != (rounds == 2) || synthetic != (rounds == 2) {
			t.Errorf("incorrect generation annotations: round=%d %+v", rounds, req.Messages)
		}
		if rounds == 2 {
			e.DisableStickerProvider()
			h.Dispose()
			return toolCallResponse("next", "send_message", "{}"), nil
		}
		return textResponse("done"), nil
	})
	var texts atomic.Int32
	run := RunContext{SendHook: func(string) error { texts.Add(1); return nil }}
	res := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
	if res.Error != nil || res.Content != "done" || rounds != 3 || texts.Load() != 1 {
		t.Fatalf("texts=%d rounds=%d result=%+v", texts.Load(), rounds, res)
	}
}

func TestGoStickerRechecksAfterAdapterWait(t *testing.T) {
	for _, pair := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "pair"}[pair], func(t *testing.T) {
			t.Setenv(sticker.ActivityEnvKey, "10")
			t.Setenv(sticker.ActivityModeEnvKey, sticker.ActivityBotTurns)
			e := &Engine{Provider: &stickerActivityProvider{responses: []core.ChatMessage{policyRequest(pair)}}}
			if err := e.InstallTools([]ToolExecutor{policyNative("send_message", "text", `{"messages":[{"type":"plain","text":"first"}]}`), policyNative("send_sticker", "image", policyImage)}, nil); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				e.RecordBotTurn()
			}
			entered, release := make(chan struct{}), make(chan struct{})
			observed := make(chan error, 1)
			run := RunContext{Context: t.Context(), CheckedSendHook: func(_ string, gate func() error) error {
				close(entered)
				<-release
				err := gate()
				observed <- err
				return err
			}, SendHook: func(string) error { t.Error("unchecked legacy delivery"); return nil }}
			done := make(chan AgentRunResult, 1)
			go func() { done <- e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run) }()
			select {
			case <-entered:
			case result := <-done:
				t.Fatalf("missing checked hook: %+v", result)
			}
			e.DisableStickerProvider()
			if err := e.RestoreGoStickerProvider(); err != nil {
				t.Error(err)
			}
			close(release)
			if err := <-observed; !errors.Is(err, toolruntime.ErrUnavailable) {
				t.Fatalf("old generation wrote: %v", err)
			}
			if result := <-done; result.Error != nil || result.Content != "done" {
				t.Fatal(result)
			}
		})
	}
}

func TestGoStickerRollbackUsesOnlyOriginalBindings(t *testing.T) {
	e := new(Engine)
	if err := e.InstallTools([]ToolExecutor{policyNative("send_sticker", "original", ""), policyNative("steal_sticker", "collect", "")}, nil); err != nil {
		t.Fatal(err)
	}
	e.DisableStickerProvider()
	// Management projections are not an authority to install an executor.
	e.ToolRegistry["send_sticker"] = policyNative("send_sticker", "replacement", "")
	delete(e.ToolRegistry, "steal_sticker")
	if err := e.RestoreGoStickerProvider(); err != nil {
		t.Fatal(err)
	}
	request, tools := e.dialogueTools(WithRunContext(t.Context(), RunContext{}), e.requestRegistry())
	if len(tools) != 2 {
		t.Fatalf("rollback omitted a registered tool: %+v", tools)
	}
	for name, want := range map[string]string{"send_sticker": "original", "steal_sticker": "collect"} {
		invocation, ok := request.bind(ToolCall{Function: ToolCallFunction{Name: name}})
		if !ok {
			t.Fatal(name)
		}
		out, err := invocation.Execute(request.ctx)
		if err != nil || out.Content != want {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
	}
}

func TestGoStickerCheckedHookPreservesDataAndMock(t *testing.T) {
	for _, tc := range []struct {
		name, content, payload string
		mock                   bool
	}{
		{"query", `{"candidates":[{"id":"fixture"}]}`, "", false},
		{"unavailable", `{"error":"unavailable"}`, "", false},
		{"mock", "image", policyImage, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stickerActivityProvider{responses: []core.ChatMessage{policyRequest(false)}}
			e := &Engine{Provider: p}
			if err := e.InstallTools([]ToolExecutor{policyNative("send_sticker", tc.content, tc.payload)}, nil); err != nil {
				t.Fatal(err)
			}
			var sends int
			run := RunContext{Mock: tc.mock, CheckedSendHook: func(string, func() error) error { t.Error("unexpected checked delivery"); return nil }, SendHook: func(string) error { sends++; return nil }}
			res := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "test"}}, run)
			if res.Error != nil || len(p.requests) != 2 || (sends == 1) != tc.mock {
				t.Fatal(res, sends)
			}
			want := tc.content
			if tc.mock {
				want = "消息已发送"
			}
			for _, m := range p.requests[1].Messages {
				if m.ToolCallID == "second" && m.Content == want {
					return
				}
			}
			t.Fatalf("lost query result: %+v", p.requests[1].Messages)
		})
	}
}
