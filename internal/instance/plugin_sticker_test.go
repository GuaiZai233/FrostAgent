//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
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

func TestPluginStickerAbsentFromAgentCandidate(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "optional-sticker").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	admin := enableStickerPlugin(t, m, id)
	item := m.instances[id]
	candidate, err := buildRuntime(candidateHost(m, item, item.config, true), func(b *runtimeBuild) error {
		b.managedPlugins = true
		b.Engine = &llm.Engine{InstanceID: id, Scope: b.Scope}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Stop()
	candidate.StartBackground()
	if candidate.stickers != nil || candidate.plugins.live[plugins.Sticker] != nil || candidate.plugins.failures[plugins.Sticker] == "" {
		t.Fatal("an absent sticker backend must not publish the opted-in provider")
	}
	if !admin.do(nil, 200).Active {
		t.Fatal("candidate changed the published generation")
	}
}

func TestPluginStickerOptInWithoutManagedVM(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		if err := configureLegacy(b); err != nil {
			return err
		}
		b.managedPlugins = false
		return nil
	})
	id := create(t, m, "sticker-no-vm").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	check := func(offered bool) {
		t.Helper()
		stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", offered)
	}
	check(true)
	ordinary := pluginAdmin{t, m, id, plugins.Bundled}
	ordinary.action("install")
	ordinary.grant(plugins.Echo)
	if s := ordinary.action("enable"); !s.Enabled || s.Active {
		t.Fatalf("sticker backend started an unselected VM: %+v", s)
	}
	ordinary.do(map[string]any{"action": "reload", "confirm": true}, 400)
	a := pluginAdmin{t, m, id, plugins.Sticker}
	s := a.do(map[string]any{"action": "install", "version": "1.0.0"}, 200)
	a.do(map[string]any{"action": "grant", "grants": s.Permissions, "sessions": []string{}, "allSessions": true, "confirm": true}, 200)
	a.do(map[string]any{"action": "enable", "confirm": true}, 200)
	for _, restart := range []bool{false, true} {
		if restart {
			if err := m.Restart(id); err != nil {
				t.Fatal(err)
			}
		}
		if s := a.do(nil, 200); !s.Enabled || s.Active || s.StickerMode != plugins.PluginMode {
			t.Fatalf("unexpected opt-in without managed VM: %+v", s)
		}
		check(false)
	}
	a.do(map[string]any{"action": "rollback", "confirm": true}, 200)
	check(true)
}

func TestPluginStickerDeclarationContract(t *testing.T) {
	tool := func(name string) core.Tool {
		return core.Tool{Name: name, Description: "fixture", Parameters: map[string]any{"type": "object"}}
	}
	const validMetadata = `{"guidance":"fixture","resumeSummaries":false}`
	for _, tc := range []struct {
		name          string
		alias         string
		subscriptions []string
		metadata      string
	}{
		{"valid", "steal_sticker", []string{"collected", "observe", "policy"}, validMetadata},
		{"other alias", "send_message", []string{"policy", "observe", "collected"}, validMetadata},
		{"duplicate alias", "send_sticker", []string{"policy", "observe", "collected"}, validMetadata},
		{"missing subscription", "steal_sticker", []string{"policy", "observe"}, validMetadata},
		{"extra subscription", "steal_sticker", []string{"policy", "observe", "collected", "other"}, validMetadata},
		{"duplicate subscription", "steal_sticker", []string{"policy", "observe", "observe"}, validMetadata},
		{"missing summary setting", "steal_sticker", []string{"policy", "observe", "collected"}, `{"guidance":"fixture"}`},
		{"unknown metadata", "steal_sticker", []string{"policy", "observe", "collected"}, `{"guidance":"fixture","resumeSummaries":false,"extra":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := stickerCandidate{stickerHost: &stickerHost{}}
			err := candidate.prepare(new(toolruntime.Registry), pluginpoc.Declaration{
				Tools: []core.Tool{tool("send_sticker"), tool(tc.alias)}, Subscriptions: tc.subscriptions, Metadata: json.RawMessage(tc.metadata),
			}, 1)
			if tc.name == "valid" {
				if err != nil || candidate.guidance != "fixture" || candidate.collection.ResumeSummaries || candidate.send.ID() == 0 || candidate.steal.ID() == 0 {
					t.Fatalf("valid declaration was not prepared: %v", err)
				}
			} else if err == nil {
				t.Fatal("invalid declaration was accepted")
			}
		})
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
	e.Models = nil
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
	store := r.stickers.store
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

func TestPluginStickerReadPartBounds(t *testing.T) {
	entry := stickerMetadata{
		ID: "fixture", Weight: 1, Description: strings.Repeat("\x00", stickerPartBytes-1) + "𠮷",
		Keywords: []string{"", strings.Repeat("<&>\u2028\u2029", 12000), "last"},
	}
	call := stickerCall{entries: []stickerMetadata{entry}}
	read := func(raw string) string {
		t.Helper()
		page, err := call.read(raw)
		if err != nil || len(page) > 96<<10 || !json.Valid([]byte(page)) {
			t.Fatalf("read %s: %d bytes, %v", raw, len(page), err)
		}
		return page
	}
	deny := func(raw string) {
		t.Helper()
		if _, err := call.read(raw); err == nil {
			t.Fatalf("unexpectedly accepted %s", raw)
		}
	}
	deny(`{"offset":0,"part":0}`)
	if header := read(`{"offset":0}`); !strings.Contains(header, `"large"`) || !strings.Contains(header, `"more":false`) {
		t.Fatal(header)
	}
	deny(`{"offset":0}`)
	deny(`{"offset":1,"part":0}`)
	deny(`{"offset":0,"part":1}`)
	var text strings.Builder
	var words []string
	continued := false
	for i := 0; ; i++ {
		raw := fmt.Sprintf(`{"offset":0,"part":%d}`, i)
		var chunk struct {
			Text      string
			Keywords  []string
			More      bool
			Continued bool
		}
		if err := json.Unmarshal([]byte(read(raw)), &chunk); err != nil || chunk.Keywords == nil {
			t.Fatalf("invalid part %d: %v", i, err)
		}
		deny(raw)
		text.WriteString(chunk.Text)
		for j, word := range chunk.Keywords {
			if j == 0 && continued {
				words[len(words)-1] += word
			} else {
				words = append(words, word)
			}
		}
		continued = chunk.Continued
		if !chunk.More {
			break
		}
	}
	if continued || text.String() != entry.Description || !slices.Equal(words, entry.Keywords) {
		t.Fatal("metadata changed across UTF-8 or keyword boundaries")
	}
	deny(`{"offset":1}`)
}

func TestPluginStickerLargeLibraryMetadata(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "large-metadata").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	if err := item.config.Update(sticker.ActivityEnvKey, "1", false); err != nil {
		t.Fatal(err)
	}
	store := item.runtime.stickers.store
	add := func(description string, keywords ...string) string {
		t.Helper()
		data := []byte("GIF89a " + description[:4])
		key := sticker.HashBytes(data)
		if err := store.Add(key, key+".gif", data); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(key, description, keywords); err != nil {
			t.Fatal(err)
		}
		return key
	}
	// The first description alone is 96 KiB. A second entry spans multiple
	// keyword chunks. The third only becomes oversized after JSON escaping.
	ascii := strings.Repeat("x", stickerPartBytes-2) + "boundary"
	first := add(ascii+strings.Repeat("x", (96<<10)-len(ascii)-4)+"tail", "short", "order")
	second := add("word", strings.Repeat("𠮷", 26<<10)+"词尾", "order", "k2", "k3", "k4", "k5", "k6", "k7", "第九词")
	third := add(strings.Repeat("<&>\u2028\u2029\x01\\\"", 3000)+"转义尾部", "order")
	last := add("regular", "order")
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
		for _, tc := range []struct {
			query string
			ids   []string
		}{
			{"tail", []string{first}}, {"boundary", []string{first}}, {"a-short-query", []string{first}},
			{"词尾", []string{second}}, {"含第九词", []string{second}}, {"转义尾部", []string{third}},
			{"regular", []string{last}}, {"order", []string{first, second, third, last}},
		} {
			out := stickerDialogue(t, item.runtime, run, "send_sticker", `{"query":"`+tc.query+`"}`, true)
			var got struct {
				Candidates []json.RawMessage `json:"candidates"`
				Hint       string            `json:"hint"`
				Truncated  bool              `json:"truncated,omitempty"`
			}
			if json.Unmarshal([]byte(out), &got) != nil || len(got.Candidates) != len(tc.ids) || got.Truncated != (tc.query != "regular") || len(out) > 32<<10 || len(writes) != 0 {
				t.Fatalf("%s %q: %.180s", version, tc.query, out)
			}
			if version == "1.1.0" {
				slices.Reverse(got.Candidates)
				data, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				out = string(data)
			}
			for i, want := range tc.ids {
				if !strings.Contains(string(got.Candidates[i]), want) {
					t.Fatalf("%s %q candidate %d: %.96s", version, tc.query, i, got.Candidates[i])
				}
			}
			if version == "go" {
				baseline[tc.query] = out
			} else if out != baseline[tc.query] {
				t.Fatalf("%s %q: candidate details or truncation differ from Go", version, tc.query)
			}
		}
		if err := item.config.Update(sticker.ConfirmEnvKey, "false", false); err != nil {
			t.Fatal(err)
		}
		for args, want := range map[string]string{`{"query":"词尾"}`: second, `{"query":"regular"}`: last, `{"id":"` + first + `"}`: first} {
			writes = nil
			out := stickerDialogue(t, item.runtime, run, "send_sticker", args, true)
			if out != "消息已发送" || len(writes) != 1 || !strings.Contains(writes[0], want) {
				t.Fatalf("%s %s: %.160s writes=%d", version, args, out, len(writes))
			}
		}
	}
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
	assets := r.stickers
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
	r.Engine.Models = nil
	if err := m.instances[id].config.Update(sticker.ActivityEnvKey, "1", false); err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a handoff")
	key := sticker.HashBytes(data)
	store := r.stickers.store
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
		func() {
			if err := r.reloadPlugin(t.Context(), plugins.Sticker); err != nil {
				t.Fatal(err)
			}
		},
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
	assets := r.stickers
	run := stickerRun(id)
	if err := m.instances[id].config.Update("ADMIN_QQ_IDS", run.ActorUserID, false); err != nil {
		t.Fatal(err)
	}
	var a pluginAdmin
	for _, change := range []func(){
		func() { a = enableStickerPlugin(t, m, id) },
		func() {
			if err := r.reloadPlugin(t.Context(), plugins.Sticker); err != nil {
				t.Fatal(err)
			}
		},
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

func TestPluginStickerOptInPersistsBeforeActivation(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "opt-in").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := pluginAdmin{t, m, id, plugins.Sticker}
	installed := a.do(map[string]any{"action": "install", "version": "1.0.0"}, 200)
	a.do(map[string]any{"action": "grant", "grants": installed.Permissions, "sessions": []string{}, "allSessions": true, "confirm": true}, 200)
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_sticker_opt_in BEFORE UPDATE ON module_payloads BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	enable := map[string]any{"action": "enable", "confirm": true}
	a.do(enable, 500)
	if s := a.do(nil, 200); s.Enabled || s.Active || s.StickerMode != plugins.GoMode {
		t.Fatal(s)
	}
	stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", true)
	if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_sticker_opt_in`); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(m.dir(id), "plugins", plugins.Sticker)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	if s := a.do(enable, 200); !s.Enabled || s.Active || s.StickerMode != plugins.PluginMode || s.Error == "" {
		t.Fatal(s)
	}
	stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", false)
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	if s := a.do(nil, 200); !s.Enabled || s.Active || s.StickerMode != plugins.PluginMode || s.Error == "" {
		t.Fatal(s)
	}
	stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", false)
	a.do(map[string]any{"action": "rollback", "confirm": true}, 200)
	stickerDialogue(t, m.instances[id].runtime, stickerRun(id), "", "", true)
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
