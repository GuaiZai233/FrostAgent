package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

const (
	csPrivateRequest = "帮我查一下我私聊里关于 needle 的记录"
	csCurrentPrompt  = "@Frost " + csPrivateRequest
)

type csHit struct {
	chathistory.Hit
	ToolRefs []string `json:"tool_refs"`
}

type csSearchResult struct {
	Source  string  `json:"source"`
	Records []csHit `json:"records"`
}

type csEnv struct {
	engine     *llm.Engine
	groupRef   string
	privateRef string
}

// csFixture stores one current group, the group speaker's own private chat,
// another user's private chat, a foreign group and another platform's private
// chat, all matching the same keyword.
func csFixture(t *testing.T) csEnv {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "cs-instance", Name: "Cross Session Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	store := chathistory.NewStore(db, "cs-instance")
	calls := toolhistory.NewStore(db, "cs-instance")
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	alice := chathistory.Scope{Platform: "qq", MessageType: "private", TargetID: "cs-alice"}
	bob := chathistory.Scope{Platform: "qq", MessageType: "private", TargetID: "cs-bob"}
	group := chathistory.Scope{Platform: "qq", MessageType: "group", TargetID: "cs-group"}
	foreign := chathistory.Scope{Platform: "qq", MessageType: "group", TargetID: "cs-foreign"}
	telegram := chathistory.Scope{Platform: "telegram", MessageType: "private", TargetID: "cs-alice"}
	records := []chathistory.Record{
		{Scope: alice, ID: "cs-a-1", MessageID: "cs-m-a-1", SenderID: "cs-alice", SenderName: "Alice", Role: "user", Content: "needle 私聊里只有 Alice 知道的约定", OccurredAt: base, DeliveryStatus: "received"},
		{Scope: alice, ID: "cs-a-2", MessageID: "cs-m-a-2", Role: "assistant", Content: "needle 回复 Alice 的私聊约定", OccurredAt: base.Add(time.Minute), DeliveryStatus: "delivered"},
		{Scope: bob, ID: "cs-b-1", MessageID: "cs-m-b-1", SenderID: "cs-bob", SenderName: "Bob", Role: "user", Content: "needle Bob 的私聊秘密", OccurredAt: base, DeliveryStatus: "received"},
		{Scope: group, ID: "cs-g-1", MessageID: "cs-m-g-1", SenderID: "cs-alice", SenderName: "Alice", Role: "user", Content: "needle 当前群的公开消息", OccurredAt: base, DeliveryStatus: "received"},
		{Scope: foreign, ID: "cs-g-2", MessageID: "cs-m-g-2", SenderID: "cs-alice", SenderName: "Alice", Role: "user", Content: "needle 另一个群的消息", OccurredAt: base, DeliveryStatus: "received"},
		{Scope: telegram, ID: "cs-tg-1", MessageID: "cs-m-tg-1", SenderID: "cs-alice", SenderName: "Alice", Role: "user", Content: "needle Telegram 的私聊", OccurredAt: base, DeliveryStatus: "received"},
	}
	for _, record := range records {
		if err := store.Save(ctx, record); err != nil {
			t.Fatalf("save %s: %v", record.ID, err)
		}
	}
	env := csEnv{
		engine:     &llm.Engine{ChatHistory: chathistory.NewRecorder(store, nil, nil), ToolHistory: calls, SessionManager: llm.NewSessionManager()},
		groupRef:   toolhistory.NewRef(),
		privateRef: toolhistory.NewRef(),
	}
	for _, record := range []toolhistory.Record{
		{Scope: group, RefID: env.groupRef, RunID: "cs-run", ActorID: "cs-alice", Tool: "fixture", SourceMessageID: "cs-m-g-1", State: "complete", OccurredAt: base.Add(2 * time.Hour)},
		{Scope: alice, RefID: env.privateRef, RunID: "cs-run", ActorID: "cs-alice", Tool: "fixture", SourceMessageID: "cs-m-a-1", State: "complete", OccurredAt: base.Add(2 * time.Hour)},
	} {
		if err := calls.Save(ctx, record); err != nil {
			t.Fatalf("save tool history %s: %v", record.RefID, err)
		}
	}
	return env
}

func csGroupRun(actor string) llm.RunContext {
	return llm.RunContext{
		SessionID: "group:cs-group", ActorUserID: actor, ActorPlatform: "onebot", AdapterID: "onebot",
		RouteScope:          modelrouter.Scope{Platform: "qq", GroupID: "cs-group"},
		IncomingUserMessage: true,
		MemorySource:        memory.GroupMessage{MessageID: "cs-current-message", Content: csCurrentPrompt},
	}
}

func csSearch(t *testing.T, tool Tool, run llm.RunContext, args string) (string, error) {
	t.Helper()
	return tool.ExecuteContext(llm.WithRunContext(context.Background(), run), args)
}

func csDecode(t *testing.T, body string) csSearchResult {
	t.Helper()
	var out csSearchResult
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode chat search result: %v (%s)", err, body)
	}
	if out.Source != "chat_history" {
		t.Fatalf("unexpected source: %q", out.Source)
	}
	return out
}

func csCrossArgs(request string) string {
	return fmt.Sprintf(`{"keywords":["needle"],"cross_session":true,"request":%q}`, request)
}

func TestChatHistoryCrossSessionGroupSpeakerReadsOwnPrivateOnly(t *testing.T) {
	env := csFixture(t)
	tool := NewChatHistoryTool(env.engine)
	run := csGroupRun("cs-alice")

	body, err := csSearch(t, tool, run, `{"keywords":["needle"]}`)
	if err != nil {
		t.Fatal(err)
	}
	got := csDecode(t, body)
	if len(got.Records) != 1 || got.Records[0].ID != "cs-g-1" || got.Records[0].MessageType != "group" || got.Records[0].TargetID != "cs-group" {
		t.Fatalf("default search must stay in the current group: %s", body)
	}
	if len(got.Records[0].ToolRefs) != 1 || got.Records[0].ToolRefs[0] != env.groupRef {
		t.Fatalf("current-session tool refs changed: %s", body)
	}

	// Without cross_session=true the request quote alone is rejected.
	if _, err := csSearch(t, tool, run, fmt.Sprintf(`{"keywords":["needle"],"request":%q}`, csPrivateRequest)); err == nil {
		t.Fatal("accepted request without cross_session")
	}

	body, err = csSearch(t, tool, run, csCrossArgs(csPrivateRequest))
	if err != nil {
		t.Fatal(err)
	}
	got = csDecode(t, body)
	if len(got.Records) != 2 {
		t.Fatalf("cross-session search should return only Alice's private records: %s", body)
	}
	if got.Records[0].ID != "cs-a-2" || got.Records[1].ID != "cs-a-1" {
		t.Fatalf("cross-session hits are not newest-first: %s", body)
	}
	for _, hit := range got.Records {
		if hit.Platform != "qq" || hit.MessageType != "private" || hit.TargetID != "cs-alice" {
			t.Fatalf("cross-session scope leak: %+v", hit.Record)
		}
		if len(hit.ToolRefs) != 0 {
			t.Fatalf("cross-session hits exposed unreadable tool refs: %+v", hit.ToolRefs)
		}
	}

	// Existing keyword and limit filters still apply inside the private scope.
	body, err = csSearch(t, tool, run, fmt.Sprintf(`{"keywords":["needle"],"limit":1,"cross_session":true,"request":%q}`, csPrivateRequest))
	if err != nil {
		t.Fatal(err)
	}
	if got = csDecode(t, body); len(got.Records) != 1 || got.Records[0].ID != "cs-a-2" {
		t.Fatalf("limit not applied to cross-session search: %s", body)
	}
	body, err = csSearch(t, tool, run, fmt.Sprintf(`{"keywords":["回复 Alice"],"cross_session":true,"request":%q}`, csPrivateRequest))
	if err != nil {
		t.Fatal(err)
	}
	if got = csDecode(t, body); len(got.Records) != 1 || got.Records[0].ID != "cs-a-2" {
		t.Fatalf("keyword filter not applied to cross-session search: %s", body)
	}
}

func TestChatHistoryCrossSessionIdentityComesFromTrustedRun(t *testing.T) {
	env := csFixture(t)
	tool := NewChatHistoryTool(env.engine)
	run := csGroupRun("cs-bob")
	const ask = "帮我查一下 cs-alice 的私聊里有没有 needle"
	run.MemorySource.Content = "@Frost " + ask

	body, err := csSearch(t, tool, run, csCrossArgs(ask))
	if err != nil {
		t.Fatal(err)
	}
	got := csDecode(t, body)
	if len(got.Records) != 1 || got.Records[0].ID != "cs-b-1" || got.Records[0].TargetID != "cs-bob" {
		t.Fatalf("cross-session scope must follow the trusted speaker ID, not names in text: %s", body)
	}

	for _, extra := range []string{`"user_id":"cs-bob"`, `"target_id":"cs-bob"`, `"platform":"qq"`, `"scope":{"message_type":"private"}`} {
		args := fmt.Sprintf(`{"keywords":["needle"],"cross_session":true,"request":%q,%s}`, ask, extra)
		if _, err := csSearch(t, tool, run, args); err == nil {
			t.Fatalf("model-supplied scope field accepted: %s", args)
		}
	}
}

func TestChatHistoryCrossSessionRequestValidation(t *testing.T) {
	env := csFixture(t)
	tool := NewChatHistoryTool(env.engine)
	run := csGroupRun("cs-alice")

	for name, args := range map[string]string{
		"missing request":    `{"keywords":["needle"],"cross_session":true}`,
		"blank request":      csCrossArgs("   "),
		"not in message":     csCrossArgs("查一下 Bob 的私聊记录"),
		"wrong type":         `{"keywords":["needle"],"cross_session":"yes","request":"帮我查一下"}`,
		"trailing json":      csCrossArgs(csPrivateRequest) + ` {}`,
		"request no opt-in":  fmt.Sprintf(`{"keywords":["needle"],"request":%q}`, csPrivateRequest),
		"request no keyword": fmt.Sprintf(`{"cross_session":true,"request":%q}`, csPrivateRequest),
	} {
		if _, err := csSearch(t, tool, run, args); err == nil {
			t.Fatalf("%s: accepted %s", name, args)
		}
	}

	other := csGroupRun("cs-alice")
	other.MemorySource.Content = "今天天气不错"
	if _, err := csSearch(t, tool, other, csCrossArgs(csPrivateRequest)); err == nil {
		t.Fatal("accepted a request that is not in the current speaker message")
	}

	empty := csGroupRun("cs-alice")
	empty.MemorySource.Content = ""
	if _, err := csSearch(t, tool, empty, csCrossArgs(csPrivateRequest)); err == nil {
		t.Fatal("accepted a request with no current message text")
	}
}

func TestChatHistoryCrossSessionDeniedForUntrustedRuns(t *testing.T) {
	env := csFixture(t)
	tool := NewChatHistoryTool(env.engine)
	for name, tc := range map[string]struct {
		mutate func(*llm.RunContext)
		want   string
	}{
		"not inbound":       {func(r *llm.RunContext) { r.IncomingUserMessage = false }, chatPrivateAccessDenied},
		"proactive":         {func(r *llm.RunContext) { r.Proactive = true }, chatPrivateAccessDenied},
		"awareness":         {func(r *llm.RunContext) { r.Awareness = true }, chatPrivateAccessDenied},
		"temp chat":         {func(r *llm.RunContext) { r.TempChat = &llm.TempChat{} }, chatPrivateAccessDenied},
		"mock":              {func(r *llm.RunContext) { r.Mock = true }, chatAccessDenied},
		"missing actor":     {func(r *llm.RunContext) { r.ActorUserID = "" }, chatAccessDenied},
		"missing platform":  {func(r *llm.RunContext) { r.ActorPlatform = "" }, chatAccessDenied},
		"foreign actor":     {func(r *llm.RunContext) { r.ActorPlatform = "telegram" }, chatAccessDenied},
		"foreign route":     {func(r *llm.RunContext) { r.RouteScope.Platform = "telegram" }, chatAccessDenied},
		"system actor":      {func(r *llm.RunContext) { r.ActorPlatform = "system" }, chatAccessDenied},
		"other group route": {func(r *llm.RunContext) { r.RouteScope.GroupID = "cs-other-group" }, ""},
	} {
		run := csGroupRun("cs-alice")
		tc.mutate(&run)
		body, err := csSearch(t, tool, run, csCrossArgs(csPrivateRequest))
		if tc.want == "" {
			// A different group is still a valid group route; cross-session must
			// resolve to Alice's private chat and never to that group's archive.
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := csDecode(t, body)
			if len(got.Records) != 2 {
				t.Fatalf("%s: expected only own private hits: %s", name, body)
			}
			for _, hit := range got.Records {
				if hit.TargetID != "cs-alice" || hit.MessageType != "private" {
					t.Fatalf("%s: scope leak: %+v", name, hit.Record)
				}
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if body != tc.want || strings.Contains(body, "needle") || strings.Contains(body, "cs-alice") {
			t.Fatalf("%s: cross-session read not denied: %s", name, body)
		}
	}
}

func TestChatHistoryCrossSessionPrivateRunReadsOwnPrivate(t *testing.T) {
	env := csFixture(t)
	tool := NewChatHistoryTool(env.engine)
	run := llm.RunContext{
		SessionID: "private:cs-alice", ActorUserID: "cs-alice", ActorPlatform: "qq", AdapterID: "onebot",
		IncomingUserMessage: true,
		MemorySource:        memory.GroupMessage{Content: "搜索我的私聊历史"},
	}
	body, err := csSearch(t, tool, run, `{"keywords":["needle"],"cross_session":true,"request":"搜索我的私聊历史"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := csDecode(t, body)
	if len(got.Records) != 2 || got.Records[0].ID != "cs-a-2" || got.Records[1].ID != "cs-a-1" {
		t.Fatalf("private run should search its own private scope: %s", body)
	}
	// Inside the speaker's own private chat the linked tool history is readable.
	if len(got.Records[1].ToolRefs) != 1 || got.Records[1].ToolRefs[0] != env.privateRef {
		t.Fatalf("own private tool refs were dropped: %s", body)
	}
	for _, hit := range got.Records {
		if hit.Platform != "qq" || hit.MessageType != "private" || hit.TargetID != "cs-alice" {
			t.Fatalf("private scope leak: %+v", hit.Record)
		}
	}
}

func csContentText(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []core.ContentPart:
		var b strings.Builder
		for _, part := range value {
			if part.Type == string(core.ContentPartTypeText) {
				b.WriteString(part.Text)
			}
		}
		return b.String()
	default:
		return fmt.Sprint(value)
	}
}

func TestChatHistoryCrossSessionResultIsNotReplayableByLaterTurns(t *testing.T) {
	env := csFixture(t)
	engine := env.engine
	searchTool := NewChatHistoryTool(engine)
	readTool := NewToolHistoryTool(engine)
	engine.ToolRegistry = map[string]llm.ToolExecutor{searchTool.Name(): searchTool, readTool.Name(): readTool}
	ctx := context.Background()
	const privateA, privateReply = "Alice 知道的约定", "回复 Alice 的私聊约定"

	// Turn A: the speaker explicitly asks for their own private history.
	runA := csGroupRun("cs-alice")
	runA.MemorySource.MessageID = "cs-source-a"
	calls, seenByA := 0, ""
	engine.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
		calls++
		if calls == 1 {
			return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
				ID: "cs-call-a", Type: "function", Function: core.ToolCallFunction{Name: searchTool.Name(), Arguments: csCrossArgs(csPrivateRequest)},
			}}}
		}
		seenByA = csContentText(req.Messages[len(req.Messages)-1].Content)
		return core.ChatMessage{Role: core.RoleAssistant, Content: "cs-final-a"}
	}}
	if result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: csCurrentPrompt}}, runA); result.Error != nil {
		t.Fatal(result.Error)
	}
	if !strings.Contains(seenByA, privateA) || !strings.Contains(seenByA, privateReply) {
		t.Fatalf("the requesting turn must still receive its own private hits: %s", seenByA)
	}

	groupScope, _ := llm.ToolHistoryScope(runA)
	refs, err := engine.ToolHistory.References(ctx, groupScope, "cs-source-a")
	if err != nil || len(refs) != 1 {
		t.Fatalf("expected one archived cross-session search in the group scope: %v %v", refs, err)
	}
	ref := refs[0]
	archived, err := engine.ToolHistory.Read(ctx, groupScope, ref)
	if err != nil {
		t.Fatal(err)
	}
	if archived.State != "complete" || !archived.Restricted {
		t.Fatalf("cross-session search archive must be marked restricted: %+v", archived)
	}
	// The persisted ModelResultRaw must already be the fixed notice: baseline
	// readers (13305b5) ignore unknown fields and keep restricted records'
	// stored ModelResultRaw, so read-side redaction alone would not protect them.
	if !strings.Contains(archived.ModelResultRaw, "已受限") || !strings.Contains(archived.ModelResultRaw, "不保留原文") || !strings.Contains(archived.ModelResultRaw, ref) {
		t.Fatalf("persisted model result is not the fixed restricted notice: %q", archived.ModelResultRaw)
	}
	if strings.Contains(archived.ModelResultRaw, privateA) || strings.Contains(archived.ModelResultRaw, privateReply) || strings.Contains(archived.ModelResultRaw, "cs-alice") {
		t.Fatalf("persisted model result kept private search text: %q", archived.ModelResultRaw)
	}
	// The authenticated inspector archive keeps the original call and result.
	if !strings.Contains(archived.ResultRaw, privateA) || !strings.Contains(archived.ArgumentsRaw, `"cross_session":true`) {
		t.Fatalf("admin archive lost the original call: %+v", archived)
	}
	visible := archived.ForModel()
	if !visible.Restricted || visible.ArgumentsRaw != "" || visible.ResultRaw != "" || visible.MCPResultRaw != "" || visible.Error != "" {
		t.Fatalf("model projection kept raw archive fields: %+v", visible)
	}
	if !strings.Contains(visible.ModelResultRaw, "已受限") || strings.Contains(visible.ModelResultRaw, "Alice") || strings.Contains(visible.ModelResultRaw, "cs-alice") || strings.Contains(visible.ModelResultRaw, "约定") {
		t.Fatalf("model projection kept private search text: %q", visible.ModelResultRaw)
	}

	// Turn B: another member of the same group discovers A's archived call via
	// recent_tool_activity and tries to read it back with read_tool_history.
	runB := csGroupRun("cs-bob")
	runB.MemorySource.Content = "随便聊聊"
	runB.MemorySource.MessageID = "cs-source-b"
	calls, seenByB, activitySeenByB := 0, "", ""
	engine.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
		calls++
		if calls == 1 {
			for _, message := range req.Messages {
				if text := csContentText(message.Content); strings.Contains(text, "recent_tool_activity") && strings.Contains(text, ref) {
					activitySeenByB = text
				}
			}
			return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
				ID: "cs-call-b", Type: "function", Function: core.ToolCallFunction{Name: readTool.Name(), Arguments: fmt.Sprintf(`{"read_target_ref_id":%q}`, ref)},
			}}}
		}
		seenByB = csContentText(req.Messages[len(req.Messages)-1].Content)
		return core.ChatMessage{Role: core.RoleAssistant, Content: "cs-final-b"}
	}}
	if result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "随便聊聊"}}, runB); result.Error != nil {
		t.Fatal(result.Error)
	}
	if activitySeenByB == "" {
		t.Fatal("later same-group turn did not receive the archived ref through recent_tool_activity")
	}
	for _, forbidden := range []string{privateA, privateReply, "私聊里只有", "回复 Alice", "私聊约定"} {
		if strings.Contains(activitySeenByB, forbidden) || strings.Contains(seenByB, forbidden) {
			t.Fatalf("later same-group turn read A's private history (%q): %s", forbidden, seenByB)
		}
	}
	if !strings.Contains(seenByB, "已受限") || !strings.Contains(seenByB, "不保留原文") {
		t.Fatalf("read_tool_history did not return the restricted notice: %s", seenByB)
	}
}

func TestChatHistorySameSessionSearchStaysReplayable(t *testing.T) {
	env := csFixture(t)
	searchTool := NewChatHistoryTool(env.engine)
	env.engine.ToolRegistry = map[string]llm.ToolExecutor{searchTool.Name(): searchTool}
	archived := archiveFixtureCall(t, env.engine, csGroupRun("cs-alice"), searchTool.Name(), `{"keywords":["needle"]}`)
	if archived.Restricted || !strings.Contains(archived.ResultRaw, "needle 当前群的公开消息") {
		t.Fatalf("ordinary same-session search must stay unrestricted: %+v", archived)
	}
	visible := readFixtureRecord(t, env.engine, csGroupRun("cs-bob"), archived.RefID)
	if visible.Restricted || !strings.Contains(visible.ModelResultRaw, "needle 当前群的公开消息") || !strings.Contains(visible.ResultRaw, "needle 当前群的公开消息") {
		t.Fatalf("ordinary same-session search must stay readable from tool history: %+v", visible)
	}
}

func TestChatHistoryCrossSessionBatchKeepsEveryResultVisible(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const instanceID = "cs-batch-instance"
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: instanceID, Name: "Batch Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	store := chathistory.NewStore(db, instanceID)
	calls := toolhistory.NewStore(db, instanceID)
	private := chathistory.Scope{Platform: "qq", MessageType: "private", TargetID: "cs-alice"}
	keywords := []string{"alpha", "bravo", "charlie"}
	base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	for k, keyword := range keywords {
		for i := 0; i < 7; i++ {
			record := chathistory.Record{
				Scope: private, ID: fmt.Sprintf("cs-batch-%d-%d", k, i), MessageID: fmt.Sprintf("cs-batch-m-%d-%d", k, i),
				SenderID: "cs-alice", SenderName: "Alice", Role: "user",
				Content:    strings.Repeat("中", 1190) + " " + keyword,
				OccurredAt: base.Add(time.Duration(k*10+i) * time.Minute), DeliveryStatus: "received",
			}
			if err := store.Save(ctx, record); err != nil {
				t.Fatal(err)
			}
		}
	}
	engine := &llm.Engine{ChatHistory: chathistory.NewRecorder(store, nil, nil), ToolHistory: calls, SessionManager: llm.NewSessionManager()}
	searchTool := NewChatHistoryTool(engine)
	readTool := NewToolHistoryTool(engine)
	engine.ToolRegistry = map[string]llm.ToolExecutor{searchTool.Name(): searchTool, readTool.Name(): readTool}
	run := csGroupRun("cs-alice")
	run.MemorySource.MessageID = "cs-batch-source"
	run.MemorySource.Content = csCurrentPrompt
	idToKeyword := map[string]string{}
	batchCalls := make([]core.ToolCall, 0, len(keywords))
	for k, keyword := range keywords {
		id := fmt.Sprintf("cs-batch-call-%d", k)
		idToKeyword[id] = keyword
		args := fmt.Sprintf(`{"keywords":[%q],"cross_session":true,"request":%q}`, keyword, csCurrentPrompt)
		batchCalls = append(batchCalls, core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: searchTool.Name(), Arguments: args}})
	}
	providerCalls := 0
	seenByKeyword := map[string]string{}
	engine.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
		providerCalls++
		if providerCalls == 1 {
			return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: batchCalls}
		}
		for _, msg := range req.Messages {
			if msg.Role != core.RoleTool {
				continue
			}
			if keyword, ok := idToKeyword[msg.ToolCallID]; ok {
				seenByKeyword[keyword] = csContentText(msg.Content)
			}
		}
		return core.ChatMessage{Role: core.RoleAssistant, Content: "cs-batch-final"}
	}}
	if result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: csCurrentPrompt}}, run); result.Error != nil {
		t.Fatal(result.Error)
	}
	if providerCalls != 2 || len(seenByKeyword) != len(keywords) {
		t.Fatalf("provider calls=%d, tool messages seen=%d", providerCalls, len(seenByKeyword))
	}
	total := 0
	for _, keyword := range keywords {
		body, ok := seenByKeyword[keyword]
		if !ok || !strings.Contains(body, keyword) || !strings.Contains(body, "已截断") || strings.Contains(body, "请用 read_tool_history 读取原文") || len(body) < 8000 {
			t.Fatalf("batched cross-session result %q lost its first delivery: len=%d body=%.300q", keyword, len(body), body)
		}
		total += len(body)
	}
	if total > llm.MaxToolOutputBytes {
		t.Fatalf("batched tool context = %d bytes, want <= %d", total, llm.MaxToolOutputBytes)
	}

	groupScope, _ := llm.ToolHistoryScope(run)
	refs, err := calls.References(ctx, groupScope, "cs-batch-source")
	if err != nil || len(refs) != len(keywords) {
		t.Fatalf("expected three archived batch calls: %v %v", refs, err)
	}
	for _, ref := range refs {
		archived, err := calls.Read(ctx, groupScope, ref)
		if err != nil || !archived.Restricted || !strings.Contains(archived.ModelResultRaw, "已受限") {
			t.Fatalf("archived batch call must be restricted: %+v %v", archived, err)
		}
		if !strings.Contains(archived.ResultRaw, "中中中中中") || strings.Contains(archived.ModelResultRaw, "中中中中中") {
			t.Fatalf("archive originals or model copy are wrong: %+v", archived)
		}
		visible := readFixtureRecord(t, engine, csGroupRun("cs-bob"), ref)
		if !visible.Restricted || visible.ResultRaw != "" || !strings.Contains(visible.ModelResultRaw, "已受限") {
			t.Fatalf("next group member could read a batch result: %+v", visible)
		}
		for _, keyword := range keywords {
			if strings.Contains(visible.ModelResultRaw, keyword) || strings.Contains(visible.ModelResultRaw, "中中中中中") {
				t.Fatalf("next group member read private batch content: %q", visible.ModelResultRaw)
			}
		}
	}
}
