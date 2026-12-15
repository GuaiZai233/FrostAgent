//go:build plugins

package instance

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
)

func TestPluginStickerOversizedIDReferencesAreCallLocal(t *testing.T) {
	id := strings.Repeat("<", 22000)
	c := stickerCall{entries: []stickerMetadata{{ID: id, Weight: 1, Description: "fixture"}}}
	deny := func(raw string) {
		t.Helper()
		if _, err := c.selectedID(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	deny(`{"argument":true}`)
	c.args = `{"id":"` + id + `"}`
	for _, raw := range []string{`{"argument":false}`, `{"argument":true,"id":"other"}`, `{"argument":true,"offset":0}`, `{"argument":true,"path":"other"}`} {
		deny(raw)
	}
	if got, err := c.selectedID(`{"argument":true}`); err != nil || got != id {
		t.Fatal("missing the complete current ID", err)
	}
	c.args = `{"id":"\ufeff\u0085` + id + ` "}`
	if got, err := c.selectedID(`{"argument":true}`); err != nil || got != "\u0085"+id {
		t.Fatal("Host and SDK resolved different IDs", err)
	}
	for _, args := range []string{`{"query":"fixture"}`, `{"id":false}`, `{"id":"old","id":"other"}`, `{"id":" "}`} {
		c.args = args
		deny(`{"argument":true}`)
	}
	deny(`{"offset":0}`)
	if page, err := c.read(`{"offset":0}`); err != nil || !strings.Contains(page, `"id":null`) || len(page) > stickerPageBytes {
		t.Fatalf("header length=%d err=%v", len(page), err)
	}
	deny(`{"offset":0}`)
	if _, err := c.read(`{"offset":0,"part":0}`); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"offset":-1}`, `{"offset":1}`, `{"offset":0,"id":"other"}`, `{"offset":0,"path":"other"}`} {
		deny(raw)
	}
	if got, err := c.selectedID(`{"offset":0}`); err != nil || got != id {
		t.Fatal("selection did not resolve to the original ID", err)
	}
	if _, err := new(stickerCall).selectedID(`{"offset":0}`); err == nil {
		t.Fatal("reference escaped its invocation")
	}
}

func TestPluginStickerConfirmLongID(t *testing.T) {
	for _, version := range []string{"go", "1.0.0", "1.1.0"} {
		t.Run(version, func(t *testing.T) {
			m, e, run, _ := stickerHistoryFixture(t)
			r := m.instances[run.InstanceID].runtime
			store := r.assembly.services.stickers.store
			id := strings.Repeat("m", 5000)
			if err := store.Add(id, "medium.png", []byte("fixture")); err != nil {
				t.Fatal(err)
			}
			if err := store.Update(id, "medium", nil); err != nil {
				t.Fatal(err)
			}
			if version != "go" {
				a := enableStickerPlugin(t, m, run.InstanceID)
				if version == "1.1.0" {
					activateStickerPlugin(a, a.do(map[string]any{"action": "upgrade", "version": version}, 200))
				}
			}
			run.TempChat = &llm.TempChat{NoMemory: true}
			var writes []string
			run.CheckedSendHook = func(payload string, check func() error) error {
				if err := check(); err != nil {
					return err
				}
				writes = append(writes, payload)
				return nil
			}
			run.SendHook = func(string) error { t.Error("unexpected independent text delivery"); return nil }
			out := stickerDialogue(t, r, run, "send_sticker", `{"query":"medium"}`, true)
			var preview struct {
				Candidates []struct{ ID string } `json:"candidates"`
			}
			if json.Unmarshal([]byte(out), &preview) != nil || len(preview.Candidates) != 1 || preview.Candidates[0].ID != id || len(writes) != 0 {
				t.Fatalf("invalid preview: %.120s", out)
			}
			for _, state := range []string{"available", "missing", "quarantined"} {
				target := preview.Candidates[0].ID
				if state == "missing" {
					target = target[:len(target)-1] + "x"
				}
				if state == "quarantined" {
					if err := store.MarkSuspectedInappropriate(id); err != nil {
						t.Fatal(err)
					}
				}
				args, _ := json.Marshal(map[string]string{"id": target})
				for _, pair := range []bool{false, true} {
					writes = nil
					e.RecordBotMessage(true)
					if pair {
						for range 4 {
							e.RecordBotTurn()
						}
					}
					var selection, text string
					e.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
						if n == 1 {
							return stickerHistoryBatch(string(args), pair), nil
						}
						for _, msg := range req.Messages {
							if msg.ToolCallID == "selection" {
								selection, _ = msg.Content.(string)
							}
							if msg.ToolCallID == "text" {
								text, _ = msg.Content.(string)
							}
						}
						content := "done"
						if n == 2 && pair && state != "available" {
							content = "<ignore_enforce_sticker />"
						}
						return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: content}}, nil
					}}
					result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
					if result.Error != nil || result.Content != "done" {
						t.Fatal(result)
					}
					if state == "available" {
						if selection != "消息已发送" || len(writes) != 1 || !strings.Contains(writes[0], id) || !strings.Contains(writes[0], "medium.png") || strings.Contains(writes[0], "first") != pair || pair && text != selection {
							t.Fatalf("pair=%t selection=%.120s text=%.120s writes=%d", pair, selection, text, len(writes))
						}
					} else if selection != `{"error":"指定表情包不存在或不可用"}` || len(writes) != 0 || pair && !strings.Contains(text, "配对贴纸准备失败") {
						t.Fatalf("%s pair=%t selection=%.120s text=%.120s writes=%d", state, pair, selection, text, len(writes))
					}
				}
			}
		})
	}
}

func TestPluginStickerOversizedImportedIDs(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "oversized-ids").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	if err := item.config.Update(sticker.ActivityEnvKey, "1", false); err != nil {
		t.Fatal(err)
	}
	store := item.runtime.assembly.services.stickers.store
	medium := strings.Repeat("m", 5000)
	for _, e := range []struct{ id, file, description string }{
		{strings.Repeat("<", 22000), "a.png", "escaped shared"},
		{strings.Repeat("b", 100000), "b.png", "unescaped"},
		{strings.Repeat("<", 17000), "c.png", "reference"},
		{medium, "d.png", "medium"},
		{"ordinary-id", "e.png", "ordinary shared"},
	} {
		if err := store.Add(e.id, e.file, []byte("fixture "+e.file)); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(e.id, e.description, nil); err != nil {
			t.Fatal(err)
		}
	}
	run := stickerRun(id)
	run.TempChat = &llm.TempChat{NoMemory: true}
	var writes []string
	run.CheckedSendHook = func(payload string, check func() error) error {
		if err := check(); err != nil {
			return err
		}
		writes = append(writes, payload)
		return nil
	}
	var a pluginAdmin
	baseline := map[string]string{}
	for _, version := range []string{"go", "1.0.0", "1.1.0"} {
		switch version {
		case "1.0.0":
			a = enableStickerPlugin(t, m, id)
		case "1.1.0":
			activateStickerPlugin(a, a.do(map[string]any{"action": "upgrade", "version": version}, 200))
		}
		if err := item.config.Update(sticker.ConfirmEnvKey, "true", false); err != nil {
			t.Fatal(err)
		}
		writes = nil
		for _, query := range []string{"escaped shared", "unescaped", "reference", "medium", "ordinary", "shared"} {
			out := stickerDialogue(t, item.runtime, run, "send_sticker", `{"query":"`+query+`"}`, true)
			var result struct {
				Candidates []struct{ ID string } `json:"candidates"`
				Truncated  bool                  `json:"truncated"`
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil || result.Candidates == nil || len(out) > 32<<10 || len(writes) != 0 {
				t.Fatalf("%s %s invalid preview: %.120s", version, query, out)
			}
			want := ""
			if query == "medium" {
				want = medium
			} else if query == "ordinary" || query == "shared" && version == "1.1.0" {
				want = "ordinary-id"
			}
			if result.Truncated != (query != "medium" && query != "ordinary") || (want == "" && len(result.Candidates) != 0) || (want != "" && (len(result.Candidates) != 1 || result.Candidates[0].ID != want)) {
				t.Fatalf("%s %s unexpected candidates: %.120s", version, query, out)
			}
			if version == "go" {
				baseline[query] = out
			} else if !(version == "1.1.0" && query == "shared") && out != baseline[query] {
				t.Fatalf("%s %s preview differs from Go", version, query)
			}
		}
		if err := item.config.Update(sticker.ConfirmEnvKey, "false", false); err != nil {
			t.Fatal(err)
		}
		for query, file := range map[string]string{"ordinary": "e.png", "medium": "d.png", "reference": "c.png"} {
			writes = nil
			out := stickerDialogue(t, item.runtime, run, "send_sticker", `{"query":"`+query+`"}`, true)
			if out != "消息已发送" || len(writes) != 1 || !strings.Contains(writes[0], file) {
				t.Fatalf("%s %s: %.120s writes=%d", version, query, out, len(writes))
			}
		}
	}
}
