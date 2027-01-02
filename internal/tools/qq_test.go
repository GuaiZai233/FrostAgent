package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"path/filepath"
)

func qqTestContext() context.Context {
	return llm.WithRunContext(context.Background(), llm.RunContext{SessionID: "fixture-session", PlatformActionHook: func(context.Context, string) (core.PlatformActionResult, error) {
		panic("tool preparation must not send")
	}})
}

func TestQQDiscoveryAndPreparation(t *testing.T) {
	tool := QQTool()
	if tool.Name() != qqextend.ToolName {
		t.Fatal(tool.Name())
	}
	definition, _ := json.Marshal(tool.Parameters())
	if len(definition) > 1500 {
		t.Fatalf("QQ schema grew to %d bytes", len(definition))
	}
	root, err := tool.ExecuteResult(context.Background(), `{"action":"discover"}`)
	if err != nil || root.PlatformActionPayload != "" || !json.Valid([]byte(root.Content)) {
		t.Fatalf("discovery: %+v %v", root, err)
	}
	for _, capability := range []string{"read_forward", "group_member_count", "group_member_list", "group_member_search", "send", "forward_bundle", "forward_message", "poke", "reaction", "recall"} {
		if !strings.Contains(string(definition), `"`+capability+`"`) || !strings.Contains(root.Content, `"`+capability+`"`) {
			t.Errorf("%s missing from schema or discover", capability)
		}
		args, _ := json.Marshal(map[string]any{"action": "discover", "capability": capability})
		result, err := tool.ExecuteResult(context.Background(), string(args))
		if err != nil || result.PlatformActionPayload != "" || !json.Valid([]byte(result.Content)) {
			t.Fatalf("discovery %q: %+v %v", capability, result, err)
		}
	}
	for _, raw := range []string{
		`{"action":"send","arguments":{"messages":[{"type":"face","data":{"id":"14"}},{"type":"dice"},{"type":"rps"},{"type":"mention_all"}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"contact","data":{"type":"qq","id":"10001"}},{"type":"music","data":{"type":"163","id":"fixture-song"}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"music","data":{"type":"custom","url":"https://example.invalid/song","audio":"https://example.invalid/audio","title":"sample"}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"location","data":{"lat":0,"lon":0}},{"type":"share","data":{"url":"https://example.invalid","title":"sample"}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"image","url":"https://example.invalid/image","summary":"fixture","name":"a.png"},{"type":"video","url":"https://example.invalid/video","thumb":"https://example.invalid/thumb"},{"type":"file","url":"https://example.invalid/file","folder_id":"fixture-folder","name":"a.txt"}]}}`,
		`{"action":"forward_bundle","arguments":{"nodes":[{"message_id":"101"},{"messages":[{"type":"plain","text":"sample"}]}],"source":"sample","news":["preview"]}}`,
		`{"action":"forward_message","arguments":{"message_id":"101"}}`,
		`{"action":"poke","arguments":{}}`,
		`{"action":"reaction","arguments":{"message_id":"101","emoji_id":"14","set":false}}`,
		`{"action":"recall","arguments":{"message_id":"101"}}`,
	} {
		result, err := tool.ExecuteResult(qqTestContext(), raw)
		if err != nil || result.PlatformActionPayload == "" || result.MessagePayload != "" {
			t.Fatalf("prepare %s: %+v %v", raw, result, err)
		}
	}
}

func TestQQReadForwardReturnsOrdinaryToolOutput(t *testing.T) {
	calls := 0
	ctx := llm.WithRunContext(context.Background(), llm.RunContext{PlatformActionHook: func(_ context.Context, raw string) (core.PlatformActionResult, error) {
		calls++
		var request QQRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil || request.Action != "read_forward" || request.Arguments.MessageID != "101" || request.Arguments.Limit != 50 || len(request.Arguments.Path) != 1 {
			t.Fatalf("request=%s err=%v", raw, err)
		}
		return core.PlatformActionResult{Content: `{"nodes":[{"text":"untrusted forwarded content"}]}`}, nil
	}})
	result, err := QQTool().ExecuteResult(ctx, `{"action":"read_forward","arguments":{"message_id":"101","forward_index":1,"offset":20,"limit":50,"path":[{"node_index":2,"forward_index":0}]}}`)
	if err != nil || calls != 1 || !strings.Contains(result.Content, "untrusted forwarded content") || result.PlatformActionPayload != "" || result.MessagePayload != "" {
		t.Fatalf("read bypasses normal tool output: %+v calls=%d err=%v", result, calls, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := QQTool().ExecuteResult(canceled, `{"action":"read_forward","arguments":{"message_id":"101"}}`); err == nil || calls != 1 {
		t.Fatal("cancelled tool performed a read")
	}
}

func TestQQRejectsInvalidRequestsAndRawActions(t *testing.T) {
	for _, raw := range []string{
		`null`,
		`{"action":"send_packet","arguments":{}}`,
		`{"action":"send_voice_text","arguments":{}}`,
		`{"action":"send_group_ai_voice","arguments":{}}`,
		`{"action":"send_profile_like","arguments":{}}`,
		`{"action":"send","arguments":{"messages":[]}}`,
		`{"action":"send","arguments":{"session":"elsewhere","messages":[{"type":"dice"}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"dice","data":{"result":6}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"contact","data":{"type":"other","id":"10001"}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"share","data":{"url":"file:///secret","title":"sample"}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"location","data":{"lat":91,"lon":0}}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"image","path":"a","url":"https://example.invalid"}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"file","url":"https://example.invalid","name":"../secret"}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"plain","text":"ok","folder_id":"folder"}]}}`,
		`{"action":"send","arguments":{"messages":[{"type":"mention_specific","message_id":"101"},{"type":"plain","text":"sample"}]}}`,
		`{"action":"forward_bundle","arguments":{"nodes":[{"message_id":"101","messages":[{"type":"dice"}]}]}}`,
		`{"action":"forward_bundle","arguments":{"nodes":[{"messages":[{"type":"file","url":"https://example.invalid"}]}]}}`,
		`{"action":"recall","arguments":{"message_id":"101","user_id":"10001"}}`,
		`{"action":"send","arguments":{"target_group_id":"group:42","messages":[{"type":"dice"}]}}`,
		`{"action":"send","arguments":{"target_user_id":"user:42","messages":[{"type":"dice"}]}}`,
		`{"action":"send","arguments":{"target_group_id":"42","target_user_id":"10001","messages":[{"type":"plain","text":"sample"}]}}`,
		`{"action":"send","arguments":{"target_user_id":"","messages":[{"type":"plain","text":"sample"}]}}`,
		`{"action":"send","arguments":{"target_group_id":null,"messages":[{"type":"plain","text":"sample"}]}}`,
		`{"action":"forward_message","arguments":{"message_id":"101","target_user_id":null}}`,
		`{"action":"send","arguments":{"Target_User_ID":null,"messages":[{"type":"plain","text":"sample"}]}}`,
		`{"action":"send","arguments":{"TARGET_GROUP_ID":"","messages":[{"type":"plain","text":"sample"}]}}`,
		`{"action":"poke","arguments":{"target_user_id":"10001"}}`,
		`{"action":"reaction","arguments":{"target_user_id":"10001","message_id":"101","emoji_id":"14"}}`,
		`{"action":"forward_message","arguments":{"message_id":"101","target_user_id":"0"}}`,
		`{"action":"poke","arguments":{"target_group_id":"42"}}`,
		`{"action":"reaction","arguments":{"target_group_id":"42","message_id":"101","emoji_id":"14"}}`,
		`{"action":"recall","arguments":{"target_group_id":"42","message_id":"101"}}`,
		`{"action":"read_forward","arguments":{}}`,
		`{"action":"group_member_search","arguments":{}}`,
		`{"action":"group_member_search","arguments":{"query":"   "}}`,
		`{"action":"group_member_search","arguments":{"query":"a","limit":21}}`,
		`{"action":"group_member_search","arguments":{"query":"a","limit":-1}}`,
		`{"action":"group_member_search","arguments":{"query":"a","target_group_id":"42"}}`,
		`{"action":"group_member_list","arguments":{"target_group_id":"42"}}`,
		`{"action":"group_member_list","arguments":{"query":"a"}}`,
		`{"action":"group_member_count","arguments":{"limit":5}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","forward_id":"arbitrary"}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","target_group_id":"42"}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","forward_index":-1}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","offset":-1}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","limit":51}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","limit":-1}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","path":[{"node_index":-1}]}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","path":[{"node_index":0,"forward_index":-1}]}}`,
		`{"action":"read_forward","arguments":{"message_id":"101","path":[{},{},{},{}]}}`,
	} {
		result, err := QQTool().ExecuteResult(qqTestContext(), raw)
		if err == nil || result.PlatformActionPayload != "" {
			t.Errorf("accepted invalid request %s: %+v %v", raw, result, err)
		}
	}
}

func TestQQDiscoveryHelpBudget(t *testing.T) {
	tool := QQTool()
	if n := len(tool.Description()); n > 350 {
		t.Errorf("QQ description grew to %d bytes", n)
	}
	for capability, maxBytes := range map[string]int{"send": 1400, "read_forward": 700} {
		result, err := tool.ExecuteResult(qqTestContext(), `{"action":"discover","capability":"`+capability+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		// Only measure static guidance, not the instance's target lists.
		var help struct{ Parameters string }
		if err := json.Unmarshal([]byte(result.Content), &help); err != nil {
			t.Fatal(err)
		}
		if n := len(help.Parameters); n == 0 || n > maxBytes {
			t.Errorf("%s help: %d bytes, want 1..%d", capability, n, maxBytes)
		}
		required := []string{"has_more", "offset=next_offset"}
		if capability == "send" {
			required = []string{"1..50", "/sandbox/", "HTTP(S)", "Never retry unknown delivery"}
		}
		for _, rule := range required {
			if !strings.Contains(help.Parameters, rule) {
				t.Errorf("%s help missing %q", capability, rule)
			}
		}
		for _, detail := range []string{"NapCat", "Ark", "transfer", "inline", "MiB"} {
			if strings.Contains(help.Parameters, detail) {
				t.Errorf("%s help exposes backend detail %q", capability, detail)
			}
		}
	}
}

func TestQQDiscoveryTargetIDContract(t *testing.T) {
	tool := QQTool()
	checkTypes := func(source, text string) {
		t.Helper()
		for _, field := range []string{"target_user_id", "target_group_id"} {
			if !strings.Contains(text, field+" (string)") {
				t.Errorf("%s: missing string type for %s", source, field)
			}
		}
	}
	checkTypes("description", tool.Description())
	for _, action := range []string{"", "send", "forward_message", "forward_bundle"} {
		result, err := tool.ExecuteResult(qqTestContext(), `{"action":"discover","capability":"`+action+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		var help struct{ Scope, Parameters string }
		if err := json.Unmarshal([]byte(result.Content), &help); err != nil {
			t.Fatal(err)
		}
		if action == "" {
			checkTypes("discover", help.Scope)
			continue
		}
		checkTypes(action, help.Parameters)
		if action == "send" {
			var example string
			for line := range strings.SplitSeq(help.Parameters, "\n") {
				if strings.HasPrefix(line, "{") {
					example = line
					break
				}
			}
			prepared, err := tool.ExecuteResult(qqTestContext(), example)
			if err != nil || !strings.Contains(prepared.PlatformActionPayload, `"target_user_id":"`) {
				t.Fatalf("missing or invalid cross-session send example: %s: %v", example, err)
			}
		}
	}
}

func TestQQTargetIDRepairHint(t *testing.T) {
	for _, field := range []string{"target_user_id", "target_group_id"} {
		for _, value := range []string{`42`, `null`, `""`, `{"private":"secret"}`} {
			raw := `{"action":"send","arguments":{"` + field + `":` + value + `,"messages":[{"type":"plain","text":"fixture"}]}}`
			result, err := QQTool().ExecuteResult(qqTestContext(), raw)
			if err == nil || result.PlatformActionPayload != "" {
				t.Fatalf("invalid target prepared: %s", raw)
			}
			hint := core.ToolFailureSummary("", err)
			if !strings.Contains(hint, "arguments."+field) || !strings.Contains(hint, "字符串") || strings.Contains(hint, "secret") || strings.Contains(hint, "42") || strings.Contains(hint, "json:") {
				t.Errorf("unexpected model hint for %s=%s: %s", field, value, hint)
			}
		}
	}
}

func TestQQTargetHintDoesNotApplyToOtherErrors(t *testing.T) {
	for _, raw := range []string{
		`{"action":"poke","arguments":{"target_user_id":42}}`,
		`{"action":"send","arguments":{"target_user_id":"42","messages":false}}`,
	} {
		result, err := QQTool().ExecuteResult(qqTestContext(), raw)
		if err == nil || result.PlatformActionPayload != "" || strings.Contains(core.ToolFailureSummary("", err), "arguments.target_user_id") {
			t.Errorf("unexpected result for %s: %+v %v", raw, result, err)
		}
	}
}

func TestQQDiscoveryShowsOnlyConfiguredTargets(t *testing.T) {
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Update(qqextend.TargetGroupsKey, "42,43", false); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(qqextend.TargetUsersKey, "10001,10002", false); err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	defer scope.Cancel()
	ctx := runtimescope.WithContext(qqTestContext(), scope)
	result, err := QQTool().ExecuteResult(ctx, `{"action":"discover","capability":"send"}`)
	if err != nil || !strings.Contains(result.Content, `"target_groups":["42","43"]`) || !strings.Contains(result.Content, `"target_users":["10001","10002"]`) || !strings.Contains(result.Content, "target_group_id") || !strings.Contains(result.Content, "target_user_id") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, test := range []struct{ raw, want string }{
		{`{"action":"send","arguments":{"target_group_id":"42","messages":[{"type":"plain","text":"fixture"}]}}`, `"target_group_id":"42"`},
		{`{"action":"send","arguments":{"target_user_id":"10001","messages":[{"type":"plain","text":"fixture"}]}}`, `"target_user_id":"10001"`},
		{`{"action":"send","arguments":{"Target_User_ID":"10001","messages":[{"type":"plain","text":"fixture"}]}}`, `"target_user_id":"10001"`},
		{`{"action":"forward_message","arguments":{"target_group_id":"42","message_id":"101"}}`, `"target_group_id":"42"`},
		{`{"action":"forward_message","arguments":{"target_user_id":"10001","message_id":"101"}}`, `"target_user_id":"10001"`},
		{`{"action":"forward_bundle","arguments":{"target_group_id":"42","nodes":[{"message_id":"101"}]}}`, `"target_group_id":"42"`},
		{`{"action":"forward_bundle","arguments":{"target_user_id":"10001","nodes":[{"message_id":"101"}]}}`, `"target_user_id":"10001"`},
	} {
		result, err := QQTool().ExecuteResult(ctx, test.raw)
		if err != nil || !strings.Contains(result.PlatformActionPayload, test.want) {
			t.Fatalf("%s -> %+v %v", test.raw, result, err)
		}
	}
}

func TestQQRejectsMissingAdapterProactiveAndMock(t *testing.T) {
	for _, run := range []llm.RunContext{{}, {Proactive: true}, {Mock: true}} {
		if run.Proactive || run.Mock {
			run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) { panic("unexpected send") }
		}
		for _, tool := range []Tool{QQTool(), SendMsgTool()} {
			args := `{"messages":[{"type":"dice"}]}`
			if tool.Name() == "qq_extend_messages" {
				args = `{"action":"send","arguments":` + args + `}`
			}
			if result, err := tool.ExecuteResult(llm.WithRunContext(context.Background(), run), args); err == nil || result.PlatformActionPayload != "" {
				t.Errorf("gate failed: %s %+v %v", tool.Name(), result, err)
			}
		}
		if _, err := QQTool().ExecuteResult(llm.WithRunContext(context.Background(), run), `{"action":"read_forward","arguments":{"message_id":"101"}}`); err == nil {
			t.Fatal("read_forward bypassed the adapter/proactive/mock gate")
		}
	}
}

func TestSendMessageRejectsQQExtensions(t *testing.T) {
	t.Setenv(sticker.ActivityEnvKey, "1")
	tool := SendMsgTool()
	for _, message := range []string{
		`{"type":"face","data":{"id":"14"}}`,
		`{"type":"dice"}`, `{"type":"rps"}`, `{"type":"mention_all"}`,
		`{"type":"contact","data":{"type":"group","id":"42"}}`,
		`{"type":"music","data":{"type":"qq","id":"fixture-song"}}`,
		`{"type":"share","data":{"url":"https://example.invalid","title":"fixture"}}`,
		`{"type":"location","data":{"lat":0,"lon":0}}`,
		`{"type":"mface","message_id":"101"}`,
		`{"type":"file","url":"https://example.invalid/file","name":"fixture.txt"}`,
		`{"type":"file","url":"https://example.invalid/file","folder_id":"fixture"}`,
		`{"type":"video","url":"https://example.invalid/video","thumb":"https://example.invalid/thumb"}`,
		`{"type":"image","url":"https://example.invalid/image","summary":"fixture"}`,
		`{"type":"image","url":"https://example.invalid/image","transfer":"inline"}`,
		`{"type":"image","url":"https://example.invalid/image","data":null}`,
		`{"type":"image","url":"https://example.invalid/image","sticker_index":0}`,
	} {
		args := `{"messages":[` + message + `]}`
		result, err := tool.ExecuteResult(qqTestContext(), args)
		if err == nil || !strings.Contains(err.Error(), qqextend.ToolName) || result.MessagePayload != "" || result.PlatformActionPayload != "" {
			t.Fatalf("extension accepted by basic tool: %s -> %+v %v", args, result, err)
		}
		result, err = QQTool().ExecuteResult(qqTestContext(), `{"action":"send","arguments":`+args+`}`)
		// Bare data/sticker_index on an image are rejected by the basic boundary
		// even when their zero values have no effect in the extension tool.
		if err != nil || result.PlatformActionPayload == "" {
			t.Fatalf("extension unavailable through dedicated tool: %s -> %+v %v", args, result, err)
		}
	}
}

func TestSendMessageKeepsBasicMediaDelivery(t *testing.T) {
	for _, native := range []bool{false, true} {
		ctx := context.Background()
		if native {
			ctx = qqTestContext()
		}
		for _, kind := range []string{"image", "record", "video", "file"} {
			args := `{"messages":[{"type":"plain","text":"fixture"},{"type":"` + kind + `","url":"https://example.invalid/media"}]}`
			result, err := SendMsgTool().ExecuteResult(ctx, args)
			if err != nil || (result.PlatformActionPayload != "") != native || (result.MessagePayload != "") == native {
				t.Fatalf("basic %s route changed (native=%v): %+v %v", kind, native, result, err)
			}
		}
	}
}

func TestQQBuildNativeComponents(t *testing.T) {
	lat, lon := 12.0, 34.0
	msgs := []Msg{
		{Type: "face", Data: &QQMessageData{ID: "14"}}, {Type: "dice"}, {Type: "rps"}, {Type: "mention_all"},
		{Type: "contact", Data: &QQMessageData{Type: "group", ID: "30001"}},
		{Type: "music", Data: &QQMessageData{Type: "qq", ID: "fixture-song"}},
		{Type: "location", Data: &QQMessageData{Lat: &lat, Lon: &lon}},
		{Type: "mface", Data: &QQMessageData{EmojiID: "abcdef012345", EmojiPackageID: "42", Key: "fixture-key"}},
		{Type: "image", URL: "https://example.invalid/image", Name: "photo.png", Summary: "sample"},
		{Type: "video", URL: "https://example.invalid/video", Thumb: "https://example.invalid/thumb"},
	}
	segments, err := BuildOneBotMessage(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != len(msgs) || segments[3].Type != "at" || segments[3].Data["qq"] != "all" || segments[8].Data["summary"] != "sample" || segments[9].Data["thumb"] != "https://example.invalid/thumb" {
		t.Fatalf("segments: %+v", segments)
	}
}

func TestQQGroupUserActionsReturnOrdinaryToolOutput(t *testing.T) {
	for _, raw := range []string{
		`{"action":"group_member_count","arguments":{}}`,
		`{"action":"group_member_list","arguments":{}}`,
		`{"action":"group_member_search","arguments":{"query":"fixture","limit":5}}`,
	} {
		calls := 0
		ctx := llm.WithRunContext(context.Background(), llm.RunContext{PlatformActionHook: func(_ context.Context, payload string) (core.PlatformActionResult, error) {
			calls++
			return core.PlatformActionResult{Content: `{"status":"ok"}`}, nil
		}})
		result, err := QQTool().ExecuteResult(ctx, raw)
		if err != nil || calls != 1 || result.Content != `{"status":"ok"}` || result.PlatformActionPayload != "" || result.MessagePayload != "" {
			t.Fatalf("%s: %+v calls=%d err=%v", raw, result, calls, err)
		}
	}
	proactive := llm.WithRunContext(context.Background(), llm.RunContext{Proactive: true, PlatformActionHook: func(context.Context, string) (core.PlatformActionResult, error) {
		t.Fatal("proactive turn reached platform")
		return core.PlatformActionResult{}, nil
	}})
	if _, err := QQTool().ExecuteResult(proactive, `{"action":"group_member_list","arguments":{}}`); err == nil {
		t.Fatal("proactive turn read group users")
	}
}
