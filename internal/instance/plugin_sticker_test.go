//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
)

func enableStickerPlugin(t *testing.T, m *Manager, id string) pluginAdmin {
	t.Helper()
	a := pluginAdmin{t, m, id, plugins.Sticker}
	s := a.do(map[string]any{"action": "install", "version": "1.0.0"}, 200)
	activateStickerPlugin(a, s)
	return a
}

func activateStickerPlugin(a pluginAdmin, s plugins.Status) {
	a.t.Helper()
	a.do(map[string]any{"action": "grant", "grants": s.Permissions, "sessions": []string{}, "allSessions": true, "confirm": true}, 200)
	s = a.do(map[string]any{"action": "enable", "confirm": true}, 200)
	if !s.Active || !s.Enabled || s.StickerMode != plugins.PluginMode || s.Error != "" {
		a.t.Fatal(s)
	}
}

func TestPluginStickerRuntimeLifecycle(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sticker").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := enableStickerPlugin(t, m, id)
	if s := a.action("disable"); s.Active || s.Enabled || s.StickerMode != plugins.PluginMode {
		t.Fatal(s)
	}
	if s := a.action("uninstall"); s.Active || s.Installed || s.StickerMode != plugins.PluginMode {
		t.Fatal(s)
	}
	if s := a.do(map[string]any{"action": "rollback", "confirm": true}, 200); s.Active || s.StickerMode != plugins.GoMode {
		t.Fatal(s)
	}
}

func stickerRun(id string) llm.RunContext {
	return llm.RunContext{AdapterID: "onebot", ActorPlatform: "onebot", ActorUserID: "synthetic-actor", InstanceID: id,
		SessionID: "private:synthetic-actor", ObservationScope: "synthetic-connection"}
}

func stickerDialogue(t *testing.T, r *Runtime, run llm.RunContext, name, args string, offered bool) string {
	t.Helper()
	e := r.Engine
	e.ModelRouter = nil
	var out string
	provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		if n == 1 {
			count := map[string]int{}
			for _, tool := range req.Tools {
				count[tool.Name]++
				if !offered && tool.Name == "send_message" && strings.Contains(tool.Description, "send_sticker") {
					t.Error("stale companion guidance")
				}
			}
			for _, alias := range []string{"send_sticker", "steal_sticker"} {
				if (count[alias] == 1) != offered || count[alias] > 1 {
					t.Errorf("unexpected registration count for %s: %d", alias, count[alias])
				}
			}
			if !offered {
				for _, msg := range req.Messages {
					if strings.Contains(fmt.Sprint(msg.Content), "表情包发送积极性") {
						t.Error("stale prompt")
					}
				}
			}
			if name != "" {
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "sticker-test", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}}}}, nil
			}
		} else {
			for _, msg := range req.Messages {
				if msg.ToolCallID == "sticker-test" {
					out = fmt.Sprint(msg.Content)
				}
			}
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
	}}
	e.Provider = provider
	res := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "test"}}, run)
	if res.Error != nil || res.Content != "done" {
		t.Fatalf("dialogue %s: %+v", name, res)
	}
	return out
}

func TestPluginStickerOldDataVersionSwitchAndRestore(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "plugin-library").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	for key, val := range map[string]string{sticker.ActivityEnvKey: "1", sticker.ConfirmEnvKey: "true"} {
		if err := item.config.Update(key, val, false); err != nil {
			t.Fatal(err)
		}
	}
	r := item.runtime
	store := r.assembly.services.stickers.store
	var keys []string
	for i := range 36 {
		data := []byte(fmt.Sprintf("GIF89a fixture %d", i))
		key := sticker.HashBytes(data)
		keys = append(keys, key)
		if err := store.Add(key, key+".gif", data); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(key, strings.Repeat("开心", 50), []string{"开心"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkSuspectedInappropriate(keys[0]); err != nil {
		t.Fatal(err)
	}
	query := func(r *Runtime, run llm.RunContext, want string) string {
		t.Helper()
		out := stickerDialogue(t, r, run, "send_sticker", `{"query":"开心"}`, true)
		out, ref, ok := strings.Cut(out, "\n(ref_id: ")
		if !ok || len(ref) < 2 || !strings.HasSuffix(ref, ")") {
			t.Fatalf("missing archive reference: %.160s", out)
		}
		var data struct {
			Candidates []struct {
				ID string `json:"id"`
			} `json:"candidates"`
			Truncated bool `json:"truncated"`
		}
		if json.Unmarshal([]byte(out), &data) != nil || len(data.Candidates) != 20 || !data.Truncated || data.Candidates[0].ID != want || strings.Contains(out, keys[0]) {
			t.Fatalf("bad candidates %.220s", out)
		}
		return out
	}
	run := stickerRun(id)
	baseline := query(r, run, keys[1])
	a := enableStickerPlugin(t, m, id)
	if out := query(r, run, keys[1]); out != baseline {
		t.Fatalf("TS result differs from Go: %.180s", out)
	}
	for _, v := range []struct{ version, key string }{{"1.1.0", keys[35]}, {"1.0.0", keys[1]}} {
		s := a.do(map[string]any{"action": "upgrade", "version": v.version}, 200)
		stickerDialogue(t, r, run, "", "", false)
		activateStickerPlugin(a, s)
		query(r, run, v.key)
	}
	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("library-copy", archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(restored.ID, true); err != nil {
		t.Fatal(err)
	}
	copyRuntime := m.instances[restored.ID].runtime
	stickerDialogue(t, copyRuntime, stickerRun(restored.ID), "", "", false)
	b := pluginAdmin{t, m, restored.ID, plugins.Sticker}
	b.do(map[string]any{"action": "rollback", "confirm": true}, 200)
	query(copyRuntime, stickerRun(restored.ID), keys[1])
	a.action("disable")
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	stickerDialogue(t, item.runtime, run, "", "", false)
	a.do(map[string]any{"action": "rollback", "confirm": true}, 200)
	query(item.runtime, run, keys[1])
}

func TestPluginStickerTempCollectionAndCommitRevocation(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "temporary").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := enableStickerPlugin(t, m, id)
	item := m.instances[id]
	r := item.runtime
	assets := r.assembly.services.stickers
	run := stickerRun(id)
	run.TempChat = &llm.TempChat{NoMemory: true}
	if err := item.config.Update("ADMIN_QQ_IDS", run.ActorUserID, false); err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a current fixture")
	key := sticker.HashBytes(data)
	loads := 0
	run.LoadObservedSticker = func(ctx context.Context, message string, index int) ([]byte, error) { loads++; return data, nil }
	assets.stealer.ObserveScoped(run.SessionID, "test-observation", 0, run.ObservationScope, nil, false)
	for _, duplicate := range []bool{false, true} {
		out := stickerDialogue(t, r, run, "steal_sticker", `{}`, true)
		if !strings.Contains(out, key) || !strings.Contains(out, fmt.Sprintf(`"duplicate":%t`, duplicate)) {
			t.Fatal(out)
		}
	}
	if e, ok := assets.store.Get(key); !ok || e.Weight != 2 || loads != 2 {
		t.Fatal(e, loads)
	}
	if err := assets.store.Update(key, "fixture", []string{"fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := item.config.Update(sticker.ActivityEnvKey, "1", false); err != nil {
		t.Fatal(err)
	}
	bad := run
	bad.ActorUserID = "synthetic-other"
	stickerDialogue(t, r, bad, "steal_sticker", `{}`, true)
	bad = run
	bad.ObservationScope = "other-connection"
	stickerDialogue(t, r, bad, "steal_sticker", `{}`, true)
	if loads != 2 {
		t.Fatal("untrusted source loaded")
	}
	bad = run
	bad.Mock = true
	stickerDialogue(t, r, bad, "", "", false)
	bad = run
	bad.InstanceID = "wrong-instance"
	stickerDialogue(t, r, bad, "", "", false)
	writes := 0
	attempt := func(change func()) string {
		t.Helper()
		run.CheckedSendHook = func(payload string, check func() error) error {
			if !strings.Contains(payload, key) {
				return fmt.Errorf("wrong image")
			}
			if change != nil {
				change()
			}
			if err := check(); err != nil {
				return err
			}
			writes++
			return nil
		}
		return stickerDialogue(t, r, run, "send_sticker", `{"id":"`+key+`"}`, true)
	}
	if out := attempt(nil); out != "消息已发送" || writes != 1 {
		t.Fatal(out, writes)
	}
	if out := attempt(func() { a.action("disable") }); out == "消息已发送" || writes != 1 {
		t.Fatal(out, writes)
	}
	stickerDialogue(t, r, run, "", "", false)
	var history int
	if err := m.db.SQL.QueryRow(`SELECT COUNT(*) FROM tool_history`).Scan(&history); err != nil || history != 0 {
		t.Fatal(history, err)
	}
}

// A model response belongs to its request snapshot, not the latest provider
// that happens to have acquired the same historical tool name.
func TestPluginStickerInFlightSwitch(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "handoff").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	r := m.instances[id].runtime
	r.Engine.ModelRouter = nil
	if err := m.instances[id].config.Update(sticker.ActivityEnvKey, "1", false); err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a handoff")
	key := sticker.HashBytes(data)
	store := r.assembly.services.stickers.store
	if err := store.Add(key, key+".gif", data); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(key, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	var a pluginAdmin
	run := stickerRun(id)
	writes := 0
	run.SendHook = func(string) error { writes++; return nil }
	run.CheckedSendHook = func(_ string, check func() error) error {
		if err := check(); err != nil {
			return err
		}
		writes++
		return nil
	}
	for _, transition := range []func(){
		func() { a = enableStickerPlugin(t, m, id) },
		func() { a.action("disable"); a.do(map[string]any{"action": "enable", "confirm": true}, 200) },
		func() { a.do(map[string]any{"action": "rollback", "confirm": true}, 200) },
	} {
		provider := &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
			seen := 0
			for _, tool := range req.Tools {
				if tool.Name == "send_sticker" {
					seen++
				}
			}
			if seen != 1 {
				t.Errorf("send_sticker registrations: %d", seen)
			}
			if n == 1 {
				transition()
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "handoff", Type: "function", Function: core.ToolCallFunction{Name: "send_sticker", Arguments: `{"id":"` + key + `"}`}}}}}, nil
			}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
		}}
		r.Engine.Provider = provider
		res := r.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
		if res.Error != nil || res.Content != "done" || provider.CallCount() != 2 || writes != 0 {
			t.Fatal(res, writes, provider.CallCount())
		}
	}
}

func TestPluginStickerRevokedWhileLoading(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "collection-generation").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	r := m.instances[id].runtime
	assets := r.assembly.services.stickers
	run := stickerRun(id)
	if err := m.instances[id].config.Update("ADMIN_QQ_IDS", run.ActorUserID, false); err != nil {
		t.Fatal(err)
	}
	var a pluginAdmin
	for _, change := range []func(){
		func() { a = enableStickerPlugin(t, m, id) },
		func() { a.do(map[string]any{"action": "rollback", "confirm": true}, 200) },
	} {
		assets.stealer.ObserveScoped(run.SessionID, "observation", 0, run.ObservationScope, nil, false)
		loaded := false
		run.LoadObservedSticker = func(_ context.Context, _ string, _ int) ([]byte, error) {
			loaded = true
			change()
			return []byte("GIF89a stale image"), nil
		}
		out := stickerDialogue(t, r, run, "steal_sticker", `{}`, true)
		if !loaded || strings.Contains(out, `"success":true`) || assets.store.Stats().Total != 0 {
			t.Fatal(loaded, out, assets.store.Stats())
		}
	}
}

func TestPluginStickerRestartAndActivationFailure(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "unavailable").ID
	other := create(t, m, "isolated").ID
	for _, instance := range []string{id, other} {
		if err := m.Enable(instance, true); err != nil {
			t.Fatal(err)
		}
	}
	a := enableStickerPlugin(t, m, id)
	for _, failure := range []bool{false, true} {
		if err := m.Enable(id, false); err != nil {
			t.Fatal(err)
		}
		if failure {
			cache := filepath.Join(m.dir(id), "plugins", plugins.Sticker)
			if err := os.Remove(cache); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cache, []byte("unavailable"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		s := a.do(nil, 200)
		if !s.Enabled || s.StickerMode != plugins.PluginMode || s.Active == failure || (s.Error != "") != failure {
			t.Fatal(s)
		}
		stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", !failure)
		stickerDialogue(t, m.instances[other].runtime, stickerRun(other), "", "", true)
	}
	a.do(map[string]any{"action": "rollback", "confirm": true}, 200)
	stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", true)
}
