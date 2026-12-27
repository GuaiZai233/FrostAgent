package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/service/botstatus"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolHistoryFixture(t *testing.T) (*llm.Engine, llm.RunContext) {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "fixture-instance", Name: "Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	return &llm.Engine{ToolHistory: toolhistory.NewStore(db, "fixture-instance"), ChatHistory: chathistory.NewRecorder(chathistory.NewStore(db, "fixture-instance"), nil, nil), SessionManager: llm.NewSessionManager()}, llm.RunContext{SessionID: "group:fixture-group", ActorUserID: "fixture-actor", ActorPlatform: "onebot", RouteScope: modelrouter.Scope{Platform: "qq", GroupID: "fixture-group"}, MemorySource: memory.GroupMessage{MessageID: "fixture-message"}}
}

func archiveFixtureCall(t *testing.T, engine *llm.Engine, run llm.RunContext, name, args string) toolhistory.Record {
	t.Helper()
	run.MemorySource.MessageID = t.Name()
	var reply string
	calls := 0
	engine.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
		calls++
		if calls == 1 {
			return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{
				ID: "fixture-call", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args},
			}}}
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == core.RoleTool {
			reply, _ = last.Content.(string)
		}
		return core.ChatMessage{Role: core.RoleAssistant, Content: "fixture-final"}
	}}
	if result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture-input"}}, run); result.Error != nil {
		t.Fatal(result.Error)
	}
	ctx := context.Background()
	scope, _ := llm.ToolHistoryScope(run)
	refs, err := engine.ToolHistory.References(ctx, scope, run.MemorySource.MessageID)
	if err != nil || len(refs) != 1 {
		t.Fatalf("expected one archived call: %v, %v", refs, err)
	}
	record, err := engine.ToolHistory.Read(ctx, scope, refs[0])
	if err != nil || record.State != "complete" || record.Tool != name || record.ArgumentsRaw != args || record.ModelResultRaw != reply || reply == "" {
		t.Fatalf("archive does not match the tool call and reply: %+v, %q, %v", record, reply, err)
	}
	return record
}

func readFixtureRecord(t *testing.T, engine *llm.Engine, run llm.RunContext, ref string) toolhistory.Record {
	t.Helper()
	ctx := llm.WithRunContext(context.Background(), run)
	body, err := fixtureHistoryReader(t, engine).ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q}`, ref))
	var record toolhistory.Record
	if err != nil || json.Unmarshal([]byte(body), &record) != nil || record.RefID != ref {
		t.Fatalf("failed to read archived call %s: %s, %v", ref, body, err)
	}
	return record
}

type toolFailureTransport struct {
	officialmcp.Transport
	cause error
}

func (t toolFailureTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return toolFailureConnection{Connection: conn, cause: t.cause}, nil
}

type toolFailureConnection struct {
	officialmcp.Connection
	cause error
}

func (c toolFailureConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == "tools/call" && c.cause != nil {
		return c.cause
	}
	return c.Connection.Write(ctx, msg)
}

type fixtureTransportTimeout struct{ error }

func (fixtureTransportTimeout) Timeout() bool   { return true }
func (fixtureTransportTimeout) Temporary() bool { return false }

func TestToolHistoryMCPFailedCallsPreserveOnlySafeReplies(t *testing.T) {
	const privateCause = "fixture-private-transport-cause"
	const validArgs = `{"value":"fixture-private-argument"}`
	for _, tc := range []struct {
		name, args, diagnosis, logged string
		cause                         error
	}{
		{name: "validation", args: strings.TrimSuffix(validArgs, "}"), diagnosis: "参数无效", logged: "unexpected end"},
		{name: "transport", args: validArgs, diagnosis: "执行结果未确认", logged: privateCause, cause: errors.New(privateCause)},
		{name: "deadline", args: validArgs, diagnosis: "执行超时", logged: privateCause, cause: fmt.Errorf("%s: %w", privateCause, context.DeadlineExceeded)},
		{name: "os-deadline", args: validArgs, diagnosis: "执行超时", logged: privateCause, cause: &os.PathError{Op: "write", Path: privateCause, Err: os.ErrDeadlineExceeded}},
		{name: "network-timeout", args: validArgs, diagnosis: "执行超时", logged: privateCause, cause: fmt.Errorf("fixture wrapper: %w", fixtureTransportTimeout{errors.New(privateCause)})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, run := toolHistoryFixture(t)
			logStore := logs.New("fixture-mcp-logs", "test", 50)
			engine.Scope = runtimescope.New(nil, nil, logStore)
			t.Cleanup(engine.Scope.Cancel)
			engine.MCPManager = mcp.NewManagerWithFactory(nil, nil, func(mcp.TransportConfig) (officialmcp.Transport, error) {
				server := officialmcp.NewServer(&officialmcp.Implementation{Name: "fixture-server", Version: "1"}, nil)
				server.AddTool(&officialmcp.Tool{Name: "fixture_tool", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *officialmcp.CallToolRequest) (*officialmcp.CallToolResult, error) {
						return &officialmcp.CallToolResult{Content: []officialmcp.Content{&officialmcp.TextContent{Text: "unexpected success"}}}, nil
					})
				serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
				if _, err := server.Connect(engine.Scope.Context(), serverTransport, nil); err != nil {
					return nil, err
				}
				return toolFailureTransport{Transport: clientTransport, cause: tc.cause}, nil
			})
			t.Cleanup(func() { engine.MCPManager.Close() })
			ctx, cancel := context.WithTimeout(engine.Scope.Context(), 3*time.Second)
			defer cancel()
			const serverID = "fixture"
			if err := engine.MCPManager.AddServer(ctx, mcp.ServerConfig{
				ID: serverID, Enabled: true, Transport: mcp.TransportConfig{Type: mcp.TransportStdio, Command: "fixture-unused"},
			}); err != nil {
				t.Fatal(err)
			}
			server, ok := engine.MCPManager.GetServer(serverID)
			if !ok {
				t.Fatal("fixture MCP server was not registered")
			}
			for !server.IsAvailable() && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			if !server.IsAvailable() {
				t.Fatalf("fixture MCP server did not connect: %s", server.LastError())
			}

			archived := archiveFixtureCall(t, engine, run, mcp.SanitizeExposedToolName(serverID, "fixture_tool"), tc.args)
			visible := readFixtureRecord(t, engine, run, archived.RefID)
			if !archived.Restricted || !visible.Restricted || visible.ArgumentsRaw != "" || visible.ResultRaw != "" || visible.MCPResultRaw != "" || visible.Error != "" || visible.ModelResultRaw != archived.ModelResultRaw {
				t.Fatalf("MCP failure escaped quarantine: %+v", visible)
			}
			if !strings.Contains(visible.ModelResultRaw, "（"+tc.diagnosis+"：") || strings.Contains(visible.ModelResultRaw, privateCause) || strings.Contains(visible.ModelResultRaw, "fixture-private-argument") {
				t.Fatalf("incorrect or unsafe MCP diagnosis: %q", visible.ModelResultRaw)
			}
			if tc.cause != nil && !strings.Contains(visible.ModelResultRaw, "先确认操作是否已生效，再决定是否重试") {
				t.Fatalf("MCP failure lost side-effect guidance: %q", visible.ModelResultRaw)
			}
			_, suffix, found := strings.Cut(visible.ModelResultRaw, " (Ref_ID: ")
			ref, _, _ := strings.Cut(suffix, ")")
			entry, logged := logStore.FindError(ref)
			if !found || !logged || !strings.Contains(entry.Content, tc.logged) {
				t.Fatalf("missing instance log for MCP failure: %+v", entry)
			}
		})
	}
}

func TestToolHistoryCrossTurnAndReadOfRead(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	session := engine.SessionManager.GetOrCreate(run.SessionID)
	orderRaw := `{"orderId":7700000000000000001,"orderIdStr":"7700000000000000001","needPay":true}`
	createCount := 0
	create := Tool{name: "fixture_create_order", parameter: map[string]any{"type": "object"}, executeContext: func(context.Context, string) (string, error) { createCount++; return orderRaw, nil }}
	_, read := installHistoryReaders(t, engine, create)
	var target string
	for phase := 0; phase < 3; phase++ {
		turn := session.ReserveSequenceTurn("fixture-lane", false, false)
		turn.Wait()
		messages, _, _ := session.PrepareTurnMessages(turn, fmt.Sprintf("fixture-input-%d", phase), fmt.Sprintf("fixture-input-%d", phase), nil)
		if phase > 0 {
			// Session history stays clean: the reference never becomes a stored message.
			encoded, _ := json.Marshal(messages)
			if strings.Contains(string(encoded), "7700000000000000001") || strings.Contains(string(encoded), target) {
				t.Fatalf("tool records must not enter session history: %s", encoded)
			}
		}
		calls := 0
		engine.Provider = specificReplyProvider{chat: func(req core.ChatRequest) core.ChatMessage {
			calls++
			if calls == 1 && phase > 0 {
				// The first request of a later turn carries the reference, not the body.
				encoded, _ := json.Marshal(req.Messages)
				if strings.Contains(string(encoded), "7700000000000000001") || !strings.Contains(string(encoded), target) {
					t.Fatalf("cross-turn request must retain reference, not body: %s", encoded)
				}
			}
			if calls == 1 {
				name, args := create.Name(), `{"product":"fixture-matcha"}`
				if phase > 0 {
					name = read.Name()
					args = fmt.Sprintf(`{"read_target_ref_id":%q}`, target)
				}
				return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: fmt.Sprintf("fixture-call-%d", phase), Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}}}
			}
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)
			if last.Role != core.RoleTool || !strings.Contains(body, "7700000000000000001") || !strings.Contains(body, "(ref_id: fa_toolcall_") {
				t.Fatalf("tool original/reference missing: %s", body)
			}
			return core.ChatMessage{Role: core.RoleAssistant, Content: "fixture-final"}
		}}
		run.Turn = turn
		run.MemorySource.MessageID = fmt.Sprintf("fixture-message-%d", phase)
		result := engine.RunMessagesWithContext(messages, run)
		turn.Done()
		if result.Error != nil {
			t.Fatal(result.Error)
		}
		records, err := engine.ToolHistory.Export(context.Background())
		if err != nil || len(records) != phase+1 {
			t.Fatalf("records: %v %v", records, err)
		}
		var latest toolhistory.Record
		for _, r := range records {
			if r.SourceMessageID == run.MemorySource.MessageID {
				latest = r
			}
		}
		if latest.State != "complete" || latest.Restricted {
			t.Fatalf("incomplete archive: %+v", latest)
		}
		if phase == 1 {
			var original toolhistory.Record
			if err := json.Unmarshal([]byte(latest.ResultRaw), &original); err != nil || original.RefID != target || original.ResultRaw != orderRaw {
				t.Fatalf("read did not return original: %+v %v", original, err)
			}
		}
		if phase == 2 {
			var previous, original toolhistory.Record
			if err := json.Unmarshal([]byte(latest.ResultRaw), &previous); err != nil || previous.RefID != target || previous.Tool != read.Name() {
				t.Fatalf("read-of-read lost shell: %+v %v", previous, err)
			}
			if err := json.Unmarshal([]byte(previous.ResultRaw), &original); err != nil || original.ResultRaw != orderRaw {
				t.Fatalf("nested original changed: %+v %v", original, err)
			}
		}
		target = latest.RefID
	}
	if createCount != 1 {
		t.Fatalf("history replay executed business tool %d times", createCount)
	}
}

func TestToolHistoryScopePagingAndInvalidArguments(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	scope, _ := llm.ToolHistoryScope(run)
	r := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID, Tool: "fixture_tool", ArgumentsRaw: `{}`, ResultRaw: strings.Repeat("原文\"\\\n", 4000), State: "complete", OccurredAt: time.Now().UTC()}
	if err := engine.ToolHistory.Save(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	tool := fixtureHistoryReader(t, engine)
	ctx := llm.WithRunContext(context.Background(), run)
	var joined strings.Builder
	for offset := 0; ; {
		body, err := tool.ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q,"offset":%d,"limit":127}`, r.RefID, offset))
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Offset int    `json:"offset"`
			Next   *int   `json:"next_offset"`
			JSON   string `json:"record_json"`
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil || page.Offset != offset || len(body) > llm.MaxToolOutputBytes {
			t.Fatalf("bad page: %s %v", body, err)
		}
		joined.WriteString(page.JSON)
		if page.Next == nil {
			break
		}
		offset = *page.Next
	}
	want, _ := json.Marshal(r)
	if joined.String() != string(want) {
		t.Fatal("pages did not reconstruct original record")
	}
	for _, args := range []string{`{}`, fmt.Sprintf(`{"read_target_ref_id":%q,"target_id":"fixture-foreign"}`, r.RefID), fmt.Sprintf(`{"read_target_ref_id":%q,"limit":0}`, r.RefID), fmt.Sprintf(`{"read_target_ref_id":%q,"offset":-1}`, r.RefID), `{} {}`} {
		if _, err := tool.ExecuteContext(ctx, args); err == nil {
			t.Fatalf("accepted invalid args: %s", args)
		}
	}
	for _, other := range []llm.RunContext{{}, {ActorUserID: run.ActorUserID, ActorPlatform: run.ActorPlatform, Mock: true}, {ActorUserID: "fixture-foreign", ActorPlatform: "qq"}, {ActorUserID: run.ActorUserID, ActorPlatform: "telegram", RouteScope: run.RouteScope}} {
		body, err := tool.ExecuteContext(llm.WithRunContext(context.Background(), other), fmt.Sprintf(`{"read_target_ref_id":%q}`, r.RefID))
		if err != nil || strings.Contains(body, "原文") {
			t.Fatalf("scope leak: %s %v", body, err)
		}
	}
	r.Restricted = true
	r.ModelResultRaw = "isolated"
	if err := engine.ToolHistory.Save(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	body, err := tool.ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q}`, r.RefID))
	if err != nil || strings.Contains(body, "原文") || !strings.Contains(body, "isolated") {
		t.Fatalf("quarantine bypass: %s %v", body, err)
	}
}

func TestHistoryToolsLateBindingAndAwarenessScope(t *testing.T) {
	archives, run := toolHistoryFixture(t)
	engine := new(llm.Engine)
	// Exercise the scope checks with an archive that becomes available late.
	// Only this unit test needs a mutable source; plugin runs pin their stores.
	source := historySource(func() (*chathistory.Recorder, *toolhistory.Store) {
		return engine.ChatHistory, engine.ToolHistory
	})
	chat, calls := chatHistoryTool(source.openChat), toolHistoryTool(source.openCalls)
	ctx := llm.WithRunContext(t.Context(), run)
	check := func(ctx context.Context, tool Tool, args, want string) {
		t.Helper()
		if got, err := tool.ExecuteContext(ctx, args); err != nil || got != want {
			t.Fatalf("%s = %q, %v, want %q", tool.Name(), got, err, want)
		}
	}
	check(ctx, chat, `{`, "聊天档案暂不可用")
	check(ctx, calls, `{`, "工具历史暂不可用")
	check(t.Context(), chat, `{`, "当前会话没有聊天档案访问权限")
	check(t.Context(), calls, `{`, "当前会话没有工具历史访问权限")

	engine.ChatHistory, engine.ToolHistory = archives.ChatHistory, archives.ToolHistory
	check(ctx, chat, `{"keywords":["fixture"]}`, `{"source":"chat_history","records":[]}`)
	scope, _ := llm.ToolHistoryScope(run)
	record := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
		Tool: "fixture", State: "complete", OccurredAt: time.Now().UTC(), ResultRaw: "fixture-result"}
	if err := engine.ToolHistory.Save(ctx, record); err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf(`{"read_target_ref_id":%q}`, record.RefID)
	want, _ := json.Marshal(record)
	check(ctx, calls, args, string(want))
	if _, err := calls.ExecuteContext(ctx, `{`); err == nil || !strings.Contains(core.ToolFailureSummary("", err), "参数无效") {
		t.Fatalf("lost invalid argument label: %v", err)
	}

	target := llm.AwarenessTargetFor(scope.Platform, "group", scope.TargetID)
	run.ActorPlatform, run.ActorUserID, run.SessionID = "system", target.SessionID, target.SessionID
	run.Proactive, run.Awareness = true, true
	ctx = llm.WithRunContext(t.Context(), run)
	check(ctx, calls, args, string(want))
	check(ctx, chat, `{"keywords":["fixture"]}`, "当前会话没有聊天档案访问权限")
	if _, err := chat.ExecuteContext(ctx, `{"after":"invalid"}`); err == nil || !strings.Contains(err.Error(), "RFC3339") {
		t.Fatalf("group platform rejection masked invalid chat input: %v", err)
	}
	run.Awareness = false
	check(llm.WithRunContext(t.Context(), run), calls, `{`, "当前会话没有工具历史访问权限")
	engine.ToolHistory = nil
	check(ctx, calls, args, "工具历史暂不可用")
}

func TestToolHistoryReferencesDiscoverableFromChatSearch(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	ctx := llm.WithRunContext(context.Background(), run)
	scope, _ := llm.ToolHistoryScope(run)
	message := chathistory.Record{Scope: scope, ID: "fixture-chat", MessageID: run.MemorySource.MessageID,
		Role: "user", Content: "fixture-matcha", OccurredAt: time.Now().UTC(), DeliveryStatus: "received"}
	if err := engine.ChatHistory.Store.Save(ctx, message); err != nil {
		t.Fatal(err)
	}
	want := toolhistory.NewRef()
	for _, target := range []string{scope.TargetID, "fixture-foreign-group"} {
		r := toolhistory.Record{Scope: scope, RefID: want, RunID: "fixture-run", ActorID: run.ActorUserID,
			Tool: "fixture-create-order", SourceMessageID: message.MessageID, State: "complete", OccurredAt: time.Now().UTC()}
		r.TargetID = target
		if target != scope.TargetID {
			r.RefID = toolhistory.NewRef()
		}
		if err := engine.ToolHistory.Save(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	chat, _ := installHistoryReaders(t, engine)
	body, err := chat.ExecuteContext(ctx, `{"keywords":["fixture-matcha"]}`)
	var result struct {
		Records []struct {
			ToolRefs []string `json:"tool_refs"`
		} `json:"records"`
	}
	if err != nil || json.Unmarshal([]byte(body), &result) != nil || len(result.Records) != 1 || len(result.Records[0].ToolRefs) != 1 || result.Records[0].ToolRefs[0] != want {
		t.Fatalf("chat search lost source association or leaked foreign refs: %s %v", body, err)
	}
}

func TestToolHistoryStickerSelectionProjection(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	scope, _ := llm.ToolHistoryScope(run)
	ctx := t.Context()
	reader := fixtureHistoryReader(t, engine)
	archive := func(tool, args, result, model string) toolhistory.Record {
		t.Helper()
		r := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
			Tool: tool, ArgumentsRaw: args, ResultRaw: result, State: "complete", OccurredAt: time.Now().UTC()}
		r.ModelResultRaw = model + "\n(ref_id: " + r.RefID + ")"
		if err := engine.ToolHistory.Save(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	const image = `{"type":"image","path":"/fixture/private-library/image.gif","is_sticker":true}`
	const payload = `{"messages":[` + image + `]}`
	const args = `{"query":"fixture"}`
	original := archive("send_sticker", args, payload, "消息已发送")
	visible := readFixtureRecord(t, engine, run, original.RefID)
	if !visible.Restricted || visible.ResultRaw != "" || visible.ArgumentsRaw != "" || visible.ModelResultRaw != original.ModelResultRaw {
		t.Fatalf("expected only the original receipt and reference: %+v", visible)
	}
	// Old copies can contain the entire record or just a fragment of its path.
	data, _ := json.Marshal(original)
	prefix, _, _ := strings.Cut(string(data), "private-library")
	for _, offset := range []int{0, 9} {
		page := toolhistory.ReadArgs{Ref: original.RefID, Offset: offset}
		if offset != 0 {
			limit := len([]rune(prefix)) + len("private-library") - offset
			page.Limit = &limit
		}
		body, err := page.EncodePage(original)
		if err != nil || !strings.Contains(body, "private-library") {
			t.Fatal("invalid old page fixture", err)
		}
		readArgs, _ := json.Marshal(page)
		copy := archive(reader.Name(), string(readArgs), body, body)
		got := readFixtureRecord(t, engine, run, copy.RefID)
		if !got.Restricted || got.ResultRaw != "" || strings.Contains(got.ModelResultRaw, "private-library") {
			t.Fatalf("old page remained readable: %+v", got)
		}
		safe, err := page.EncodePage(visible)
		if err != nil {
			t.Fatal(err)
		}
		fresh := archive(reader.Name(), string(readArgs), safe, safe)
		if got := readFixtureRecord(t, engine, run, fresh.RefID); got.Restricted || got.ResultRaw != safe {
			t.Fatal("a verified safe page was lost")
		}
	}
	const text = `{"messages":[{"type":"plain","text":"fixture"}]}`
	const pair = `{"messages":[{"type":"plain","text":"fixture"},` + image + `]}`
	for _, old := range []toolhistory.Record{
		archive("send_sticker", args, payload, payload),
		archive("send_sticker", args, payload, pair),
		archive("send_message", text, text, pair),
	} {
		got := readFixtureRecord(t, engine, run, old.RefID)
		if !got.Restricted || got.ResultRaw != "" || strings.Contains(got.ModelResultRaw, "private-library") || strings.Contains(got.ModelResultRaw, "已发送") || !strings.HasSuffix(got.ModelResultRaw, "(ref_id: "+old.RefID+")") {
			t.Fatalf("unsafe or misleading legacy delivery reply: %+v", got)
		}
	}
	const preview = `{"candidates":[{"id":"fixture","description":"image.gif"}],"hint":"choose"}`
	for _, safe := range []toolhistory.Record{
		archive("send_sticker", args, preview, preview),
		archive("send_message", payload, payload, "消息已发送"),
		archive("fixture_other", args, payload, payload),
	} {
		if got := readFixtureRecord(t, engine, run, safe.RefID); got != safe {
			t.Fatalf("unrelated record changed: %+v", got)
		}
	}
	foreign, mock := run, run
	foreign.RouteScope.GroupID = "fixture-other-group"
	mock.Mock = true
	for _, other := range []llm.RunContext{foreign, mock} {
		body, err := reader.ExecuteContext(llm.WithRunContext(ctx, other), fmt.Sprintf(`{"read_target_ref_id":%q}`, original.RefID))
		if err != nil || strings.Contains(body, original.RefID) || strings.Contains(body, "private-library") || strings.Contains(body, "已发送") {
			t.Fatalf("unauthorized read: %s %v", body, err)
		}
	}
	panel, err := botstatus.New(engine, "test", "").GetToolHistoryEntry(ctx, connect.NewRequest(&v1.GetToolHistoryEntryRequest{RefId: original.RefID, IncludeResult: true}))
	if err != nil || !panel.Msg.Restricted || panel.Msg.ResultRaw != payload || panel.Msg.ModelResultRaw != original.ModelResultRaw {
		t.Fatal("inspector lost the original selection or receipt", err)
	}
	if stored, err := engine.ToolHistory.Read(ctx, scope, original.RefID); err != nil || stored != original {
		t.Fatal("model read changed the persisted selection", err)
	}
}

func TestToolHistoryHidesTruncatedStickerSelectionAndArchivedPage(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	scope, _ := llm.ToolHistoryScope(run)
	ctx := t.Context()
	store, err := sticker.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Legacy imports can have a short file name and a long URL-escaped ID.
	id := strings.Repeat("<", 22000)
	if err := store.Add(id, "a.png", []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(id, "fixture", nil); err != nil {
		t.Fatal(err)
	}
	const legacyOutputLimit = 64 << 10
	selection, err := stickerImageResult(store, "", id)
	if err != nil || len(selection.Content) <= legacyOutputLimit {
		t.Fatal("expected an oversized Go sticker selection", err)
	}
	// The old dispatcher truncated inside the ASCII URL, after the private
	// path but before is_sticker, then appended the notice and reference.
	prefix := selection.Content[:legacyOutputLimit]
	if !strings.Contains(prefix, "a.png") || !strings.Contains(prefix, "%3C") || strings.Contains(prefix, "is_sticker") {
		t.Fatal("unexpected legacy selection layout")
	}
	original := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
		Tool: "send_sticker", ArgumentsRaw: `{"query":"fixture"}`, ResultRaw: selection.Content, State: "complete", OccurredAt: time.Now().UTC()}
	ref := "\n(ref_id: " + original.RefID + ")"
	original.ModelResultRaw = prefix + "\n...(工具输出过长，已截断)" + ref
	if err := engine.ToolHistory.Save(ctx, original); err != nil {
		t.Fatal(err)
	}
	// A previous read could have copied the path from model_result_raw even
	// after the full result and arguments had already been quarantined.
	legacy := original
	legacy.Restricted, legacy.ResultRaw, legacy.ArgumentsRaw = true, "", ""
	limit := 1024
	page := toolhistory.ReadArgs{Ref: original.RefID, Offset: 9, Limit: &limit}
	body, err := page.EncodePage(legacy)
	if err != nil || !strings.Contains(body, "a.png") {
		t.Fatal("expected a path in the archived page", err)
	}
	args, _ := json.Marshal(page)
	copy := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
		Tool: "read_tool_history", ArgumentsRaw: string(args), ResultRaw: body, State: "complete", OccurredAt: time.Now().UTC()}
	copy.ModelResultRaw = body + "\n(ref_id: " + copy.RefID + ")"
	if err := engine.ToolHistory.Save(ctx, copy); err != nil {
		t.Fatal(err)
	}
	if got := readFixtureRecord(t, engine, run, copy.RefID); !got.Restricted || got.ResultRaw != "" || strings.Contains(got.ModelResultRaw, "a.png") {
		t.Error("archived read reproduced the truncated path")
	}
	if got := original.ForModel(); !got.Restricted || got.ResultRaw != "" || got.ModelResultRaw != "表情包交付数据已隐藏。"+ref {
		t.Fatal("truncated selection was not replaced by a neutral notice and reference")
	} else if readFixtureRecord(t, engine, run, original.RefID) != got {
		t.Fatal("direct read did not apply the selection projection")
	}
	if got, err := engine.ToolHistory.ReadForInspection(ctx, original.RefID); err != nil || got != original {
		t.Fatal("administrator lost the original or truncated reply", err)
	}
	for _, safe := range []string{"消息已发送", "独立诊断\n...(工具输出过长，已截断)"} {
		original.ModelResultRaw = safe + ref
		if got := original.ForModel(); !got.Restricted || got.ResultRaw != "" || got.ModelResultRaw != original.ModelResultRaw {
			t.Error("independent reply was changed")
		}
	}
}

func TestToolHistoryOversizedStickerPairReadStaysQuarantined(t *testing.T) {
	for _, toolName := range []string{"send_message", "send_sticker"} {
		for _, field := range []string{"content", "payload"} {
			t.Run(toolName+"/"+field, func(t *testing.T) {
				t.Setenv(sticker.ActivityEnvKey, "10")
				t.Setenv(sticker.ActivityModeEnvKey, sticker.ActivityBotTurns)
				engine, run := toolHistoryFixture(t)
				engine.MaxIterations = 5
				sends := 0
				run.SendHook = func(string) error { sends++; return nil }
				outputs := map[string]core.ToolExecutionResult{
					"send_message": {Content: "fixture-prepared", MessagePayload: `{"messages":[{"type":"plain","text":"fixture-text"}]}`},
					"send_sticker": {Content: "fixture-prepared", MessagePayload: `{"messages":[{"type":"image","path":"/fixture/sticker.png","is_sticker":true}]}`},
				}
				output := outputs[toolName]
				oversized := strings.Repeat("x", 64*1024+1) + "fixture-uninspected"
				if field == "content" {
					output.Content = oversized
				} else {
					output.MessagePayload = oversized
				}
				output.RawResult = `{"content":[{"type":"text","text":"fixture-private-mcp-original"}]}`
				outputs[toolName] = output
				engine.ToolRegistry = map[string]llm.ToolExecutor{}
				for name, value := range outputs {
					engine.ToolRegistry[name] = Tool{name: name, executeResult: func(context.Context, string) (core.ToolExecutionResult, error) { return value, nil }}
				}
				for range 5 {
					engine.RecordBotTurn()
				}
				calls := 0
				engine.Provider = specificReplyProvider{chat: func(core.ChatRequest) core.ChatMessage {
					calls++
					if calls > 1 {
						return core.ChatMessage{Role: core.RoleAssistant, Content: "fixture-final"}
					}
					var batch []core.ToolCall
					for _, name := range []string{"send_message", "send_sticker"} {
						batch = append(batch, core.ToolCall{ID: name + "-fixture", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: `{"fixture":"private-argument"}`}})
					}
					return core.ChatMessage{Role: core.RoleAssistant, ToolCalls: batch}
				}}
				if result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture-input"}}, run); result.Error != nil {
					t.Fatal(result.Error)
				}
				if sends != 0 {
					t.Fatal("oversized pair was sent")
				}
				records, err := engine.ToolHistory.Export(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				var archived toolhistory.Record
				for _, record := range records {
					if record.Tool == toolName {
						archived = record
					}
				}
				if archived.State != "complete" || archived.ResultRaw != output.Content || archived.MCPResultRaw != output.RawResult {
					t.Fatal("oversized execution original was not retained")
				}
				body, err := fixtureHistoryReader(t, engine).ExecuteContext(llm.WithRunContext(context.Background(), run), fmt.Sprintf(`{"read_target_ref_id":%q}`, archived.RefID))
				var read toolhistory.Record
				if err != nil || json.Unmarshal([]byte(body), &read) != nil || read.RefID != archived.RefID || !read.Restricted || read.ArgumentsRaw != "" || read.ResultRaw != "" || read.MCPResultRaw != "" || !strings.Contains(read.ModelResultRaw, "工具结果过大") {
					t.Fatalf("read exposed an uninspected oversized original: restricted=%t ref=%s bytes=%d err=%v", read.Restricted, read.RefID, len(body), err)
				}
			})
		}
	}
}

func TestToolHistoryPanelInspectionDoesNotRelaxModelQuarantine(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	ctx := llm.WithRunContext(context.Background(), run)
	scope, _ := llm.ToolHistoryScope(run)
	record := toolhistory.Record{
		Scope:           scope,
		RefID:           toolhistory.NewRef(),
		RunID:           "fixture-run",
		ActorID:         run.ActorUserID,
		Tool:            "mcp__anysearch__extract",
		SourceMessageID: run.MemorySource.MessageID,
		ArgumentsRaw:    `{"url":"https://example.invalid/restricted"}`,
		ResultRaw:       "[FrostAgent 错误] MCP 工具执行失败 (Ref_ID: fixture-err)",
		MCPResultRaw:    `{"content":[{"type":"text","text":"extract_failed\nUnable to extract content from the URL."}],"isError":true}`,
		ModelResultRaw:  "[FrostAgent 错误] MCP 工具执行失败 (Ref_ID: fixture-err)",
		Error:           "fixture-private-error",
		State:           "complete",
		Restricted:      true,
		OccurredAt:      time.Now().UTC(),
	}
	if err := engine.ToolHistory.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	statusService := botstatus.New(engine, "test", "")
	argsResp, err := statusService.GetToolHistoryEntry(context.Background(), connect.NewRequest(&v1.GetToolHistoryEntryRequest{RefId: record.RefID}))
	if err != nil || !argsResp.Msg.ArgumentsAvailable || argsResp.Msg.ArgumentsRaw != record.ArgumentsRaw || !argsResp.Msg.Restricted {
		t.Fatalf("panel could not inspect restricted arguments: %+v %v", argsResp, err)
	}
	resResp, err := statusService.GetToolHistoryEntry(context.Background(), connect.NewRequest(&v1.GetToolHistoryEntryRequest{RefId: record.RefID, IncludeResult: true}))
	if err != nil || !resResp.Msg.ResultAvailable || resResp.Msg.ResultRaw != record.ResultRaw || resResp.Msg.McpResultRaw != record.MCPResultRaw || resResp.Msg.ErrorRaw != record.Error {
		t.Fatalf("panel could not inspect restricted diagnostics: %+v %v", resResp, err)
	}
	modelBody, err := fixtureHistoryReader(t, engine).ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q}`, record.RefID))
	if err != nil {
		t.Fatal(err)
	}
	var read toolhistory.Record
	if err := json.Unmarshal([]byte(modelBody), &read); err != nil {
		t.Fatal(err)
	}
	if !read.Restricted || read.ArgumentsRaw != "" || read.ResultRaw != "" || read.MCPResultRaw != "" || read.Error != "" || read.ModelResultRaw != record.ModelResultRaw {
		t.Fatalf("model read_tool_history bypassed quarantine: %+v", read)
	}
}

func TestToolHistoryPreservesRestrictedPagesAfterSourceCompletes(t *testing.T) {
	for _, state := range []string{"running", "executed"} {
		t.Run(state, func(t *testing.T) {
			engine, run := toolHistoryFixture(t)
			_, reader := installHistoryReaders(t, engine)
			ctx := context.Background()
			scope, _ := llm.ToolHistoryScope(run)
			const private = "fixture-private-result"
			source := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
				Tool: "fixture_tool", ArgumentsRaw: `{"fixture":"fixture-private-argument"}`, State: state, Restricted: true, OccurredAt: time.Now().UTC()}
			if state == "executed" {
				source.ResultRaw = private
				source.CompletedAt = time.Now().UTC()
			}
			if err := engine.ToolHistory.Save(ctx, source); err != nil {
				t.Fatal(err)
			}
			// The nonzero Unicode offset returns a page even though the source is short.
			const offset, limit = 9, 700
			args := fmt.Sprintf(`{"read_target_ref_id":%q,"offset":%d,"limit":%d}`, source.RefID, offset, limit)
			safePage := archiveFixtureCall(t, engine, run, reader.Name(), args)
			if !strings.Contains(safePage.ResultRaw, `\"state\":\"`+state+`\"`) || strings.Contains(safePage.ResultRaw, "fixture-private-") {
				t.Fatalf("expected a projected page of a %s source: %s", state, safePage.ResultRaw)
			}
			unsafeSource := source.ForModel()
			unsafeSource.ResultRaw = private
			if source.CompletedAt.IsZero() {
				source.CompletedAt = time.Now().UTC()
			}
			source.State = "complete"
			source.ResultRaw = private
			source.ModelResultRaw = "fixture-safe-final (" + source.RefID + ")"
			if err := engine.ToolHistory.Save(ctx, source); err != nil {
				t.Fatal(err)
			}
			visible := readFixtureRecord(t, engine, run, safePage.RefID)
			if visible.Restricted || visible.ResultRaw != safePage.ResultRaw || visible.ModelResultRaw != safePage.ModelResultRaw {
				t.Fatalf("earlier restricted page was lost after the source completed: %+v", visible)
			}

			pageLimit := limit
			unsafeBody, err := (toolhistory.ReadArgs{Ref: source.RefID, Offset: offset, Limit: &pageLimit}).EncodePage(unsafeSource)
			if err != nil || !strings.Contains(unsafeBody, private) {
				t.Fatalf("invalid private-page fixture: %s, %v", unsafeBody, err)
			}
			unsafePage := safePage
			unsafePage.RefID = toolhistory.NewRef()
			unsafePage.ResultRaw = unsafeBody
			unsafePage.ModelResultRaw = unsafePage.ResultRaw + "\n(ref_id: " + unsafePage.RefID + ")"
			if err := engine.ToolHistory.Save(ctx, unsafePage); err != nil {
				t.Fatal(err)
			}
			visible = readFixtureRecord(t, engine, run, unsafePage.RefID)
			if !visible.Restricted || visible.ResultRaw != "" || strings.Contains(visible.ModelResultRaw, private) {
				t.Fatalf("unverified copy of the earlier page escaped quarantine: %+v", visible)
			}
		})
	}
}

func TestToolHistoryHidesLegacyDiagnosticsAndPagedCopies(t *testing.T) {
	engine, run := toolHistoryFixture(t)
	scope, _ := llm.ToolHistoryScope(run)
	ctx := llm.WithRunContext(context.Background(), run)
	reader := fixtureHistoryReader(t, engine)
	const private = "fixture-private-host-path"
	for _, tc := range []struct {
		tool, result, rawError string
	}{
		{"send_rich_image", "工具执行失败：" + private, private},
		{"send_rich_image", "QQ 操作失败：" + private, ""},
		{"send_message", `{"ok":false,"results":[{"index":0,"status":"unknown","error":"` + private + `"}],"retry_unknown":false}`, ""},
	} {
		original := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
			Tool: tc.tool, ArgumentsRaw: `{}`, ResultRaw: tc.result, ModelResultRaw: tc.result, Error: tc.rawError,
			State: "complete", OccurredAt: time.Now().UTC()}
		original.ModelResultRaw += "\n(ref_id: " + original.RefID + ")"
		if err := engine.ToolHistory.Save(ctx, original); err != nil {
			t.Fatal(err)
		}
		args := fmt.Sprintf(`{"read_target_ref_id":%q}`, original.RefID)
		read, err := reader.ExecuteContext(ctx, args)
		if err != nil || strings.Contains(read, private) || !strings.Contains(read, "先确认操作是否已生效") || !strings.Contains(read, "(ref_id: "+original.RefID+")") {
			t.Fatalf("unsafe legacy result: %q %v", read, err)
		}
		if tc.tool == "send_message" && (!strings.Contains(read, "unknown") || !strings.Contains(read, "retry_unknown")) {
			t.Fatalf("lost QQ receipt status: %s", read)
		}
		previousRead := toolhistory.Record{Scope: scope, RefID: toolhistory.NewRef(), RunID: "fixture-run", ActorID: run.ActorUserID,
			Tool: reader.Name(), ArgumentsRaw: args, ResultRaw: fmt.Sprintf(`{"ref_id":%q,"record_json":%q}`, original.RefID, private),
			State: "complete", OccurredAt: time.Now().UTC()}
		previousRead.ModelResultRaw = previousRead.ResultRaw + "\n(ref_id: " + previousRead.RefID + ")"
		if err := engine.ToolHistory.Save(ctx, previousRead); err != nil {
			t.Fatal(err)
		}
		read, err = reader.ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q}`, previousRead.RefID))
		if err != nil || strings.Contains(read, private) || !strings.Contains(read, "原工具引用") {
			t.Fatalf("unsafe archived read result: %q %v", read, err)
		}
		for _, freshArgs := range []string{args, fmt.Sprintf(`{"read_target_ref_id":%q,"offset":10,"limit":160}`, original.RefID)} {
			safe, err := reader.ExecuteContext(ctx, freshArgs)
			if err != nil {
				t.Fatal(err)
			}
			fresh := previousRead
			fresh.RefID, fresh.ArgumentsRaw, fresh.ResultRaw = toolhistory.NewRef(), freshArgs, safe
			fresh.ModelResultRaw = safe + "\n(ref_id: " + fresh.RefID + ")"
			if err := engine.ToolHistory.Save(ctx, fresh); err != nil {
				t.Fatal(err)
			}
			nested, err := reader.ExecuteContext(ctx, fmt.Sprintf(`{"read_target_ref_id":%q}`, fresh.RefID))
			var archivedRead toolhistory.Record
			if err != nil || json.Unmarshal([]byte(nested), &archivedRead) != nil || archivedRead.Restricted || archivedRead.ResultRaw != safe {
				t.Fatalf("safe archived read did not round trip: %q %v", nested, err)
			}
		}
		archived, err := engine.ToolHistory.Read(ctx, scope, original.RefID)
		if err != nil || archived.ModelResultRaw != original.ModelResultRaw {
			t.Fatal("legacy projection changed the archived original", err)
		}
	}
}
