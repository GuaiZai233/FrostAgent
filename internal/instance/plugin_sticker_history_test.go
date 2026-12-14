//go:build plugins

package instance

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

func stickerHistoryFixture(t *testing.T) (*Manager, *llm.Engine, llm.RunContext, string) {
	t.Helper()
	m := testManager(t)
	id := create(t, m, "fixture-history").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	for k, v := range map[string]string{sticker.ActivityEnvKey: "10", sticker.ActivityModeEnvKey: sticker.ActivityBotTurns, sticker.ConfirmEnvKey: "true"} {
		if err := item.config.Update(k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("GIF89a history fixture")
	key := sticker.HashBytes(data)
	store := item.runtime.assembly.services.stickers.store
	if err := store.Add(key, key+".gif", data); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(key, "fixture", []string{"fixture"}); err != nil {
		t.Fatal(err)
	}
	e := item.runtime.Engine
	e.ModelRouter = nil
	return m, e, stickerRun(id), key
}

func stickerHistoryBatch(args string, pair bool) *core.ChatResponse {
	var calls []core.ToolCall
	if pair {
		calls = append(calls, core.ToolCall{ID: "text", Type: "function", Function: core.ToolCallFunction{Name: "send_message", Arguments: `{"messages":[{"type":"plain","text":"first"}]}`}})
	}
	calls = append(calls, core.ToolCall{ID: "selection", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: args}})
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: calls}}
}

func TestPluginStickerRetiredPreviewOnlyRemovedFromModelView(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pair, replace bool
	}{{"query", false, false}, {"required pair", true, false}, {"new generation", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			m, e, run, key := stickerHistoryFixture(t)
			a := enableStickerPlugin(t, m, run.InstanceID)
			if tc.pair {
				for range 4 {
					e.RecordBotTurn()
				}
			}
			var ordinary int
			run.SendHook = func(payload string) error {
				if !strings.Contains(payload, "ordinary") {
					t.Error("query leaked first half of pair")
				}
				ordinary++
				return nil
			}
			run.CheckedSendHook = func(string, func() error) error { t.Error("query attempted delivery"); return nil }
			provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
				if n == 1 {
					return stickerHistoryBatch(`{"query":"fixture"}`, tc.pair), nil
				}
				var preview, matchingCall, textReply int
				for _, msg := range req.Messages {
					for _, call := range msg.ToolCalls {
						if call.ID == "selection" && call.Function.Name == "send_sticker" {
							matchingCall++
						}
					}
					if msg.ToolCallID == "text" {
						textReply++
						if !strings.Contains(fmt.Sprint(msg.Content), "配对贴纸准备失败") {
							t.Errorf("pair lost its original preparation failure: %v", msg.Content)
						}
					}
					if msg.ToolCallID == "selection" {
						preview++
						body := fmt.Sprint(msg.Content)
						if strings.Contains(body, "send_sticker(id)") != (n == 2) || strings.Contains(body, key) != (n == 2) {
							t.Errorf("request %d: stale or missing preview %s", n, body)
						}
					}
				}
				if preview != 1 || matchingCall != 1 || (textReply == 1) != tc.pair {
					t.Errorf("lost call/result pair on request %d", n)
				}
				if n == 2 {
					a.action("disable")
					if tc.replace {
						a.do(map[string]any{"action": "enable", "confirm": true}, 200)
					}
					return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "ordinary", Type: "function", Function: core.ToolCallFunction{Name: "send_message", Arguments: `{"messages":[{"type":"plain","text":"ordinary"}]}`}}}}}, nil
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
			}}
			e.Provider = provider
			result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "test"}}, run)
			if result.Error != nil || result.Content != "done" || provider.CallCount() != 3 || ordinary != 1 {
				t.Fatalf("result=%+v ordinary=%d", result, ordinary)
			}
			records, err := e.ToolHistory.Export(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range records {
				if r.Tool == "send_sticker" && strings.Contains(r.ResultRaw, "send_sticker(id)") && strings.Contains(r.ModelResultRaw, key) && r.State == "complete" {
					return
				}
			}
			t.Fatal("preview redaction changed the original archive")
		})
	}
}

func TestPluginStickerSelectionArchiveMatchesNative(t *testing.T) {
	for _, pair := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "pair"}[pair], func(t *testing.T) {
			m, e, run, key := stickerHistoryFixture(t)
			selectImage := func(id string, fail bool) toolhistory.Record {
				t.Helper()
				run.ToolHistoryRunID = id
				if pair {
					for range 4 {
						e.RecordBotTurn()
					}
				}
				var attempts int
				run.CheckedSendHook = func(payload string, check func() error) error {
					if err := check(); err != nil {
						return err
					}
					attempts++
					if !strings.Contains(payload, key) || strings.Contains(payload, "first") != pair {
						t.Error("wrong platform payload")
					}
					records, err := e.ToolHistory.Export(t.Context())
					if err != nil {
						return err
					}
					for _, r := range records {
						if r.RunID == id && r.Tool == "send_sticker" {
							if !r.Restricted || r.State != "executed" || r.ModelResultRaw != "" || !strings.Contains(r.ResultRaw, key) {
								t.Errorf("invalid pre-ACK archive for %s: %+v", id, r)
							}
							if fail {
								return context.DeadlineExceeded
							}
							return nil
						}
					}
					return fmt.Errorf("selection was not archived before delivery")
				}
				e.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
					if n == 1 {
						return stickerHistoryBatch(`{"id":"`+key+`"}`, pair), nil
					}
					for _, msg := range req.Messages {
						if msg.ToolCallID == "selection" && strings.Contains(fmt.Sprint(msg.Content), ".gif") {
							t.Error("path leaked into model result")
						}
					}
					content := "done"
					if n == 2 && pair && fail {
						content = "<ignore_enforce_sticker />"
					}
					return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: content}}, nil
				}}
				result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "test"}}, run)
				if result.Error != nil || result.Content != "done" || attempts != 1 {
					t.Fatal(id, result, attempts)
				}
				records, err := e.ToolHistory.Export(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range records {
					if r.RunID == id && r.Tool == "send_sticker" {
						admin, err := e.ToolHistory.ReadForInspection(t.Context(), r.RefID)
						if err != nil || admin.State != "complete" || admin.Restricted != fail || !strings.Contains(admin.ResultRaw, key) || strings.Contains(admin.ModelResultRaw, "消息已发送") == fail {
							t.Fatalf("invalid final archive for %s: restricted=%t raw bytes=%d state=%s err=%v", id, admin.Restricted, len(admin.ResultRaw), admin.State, err)
						}
						visible := e.ToolHistory.ModelRecord(t.Context(), admin)
						if !visible.Restricted || visible.ResultRaw != "" || visible.ModelResultRaw != admin.ModelResultRaw || strings.Contains(visible.ModelResultRaw, ".gif") {
							t.Errorf("%s leaked a library path or lost its receipt in read_tool_history", id)
						}
						return admin
					}
				}
				t.Fatal("selection not archived")
				return toolhistory.Record{}
			}
			native := selectImage("fixture-native", false)
			enableStickerPlugin(t, m, run.InstanceID)
			for _, failed := range []bool{false, true} {
				plugin := selectImage(fmt.Sprintf("fixture-plugin-%t", failed), failed)
				if plugin.ResultRaw != native.ResultRaw {
					t.Fatalf("selected image differs: native=%s plugin=%s", native.ResultRaw, plugin.ResultRaw)
				}
			}
		})
	}
}
