package onebot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/observation"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/gorilla/websocket"
)

func enableHistoryTest(t *testing.T, engine *llm.Engine) *storage.DB {
	t.Helper()
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInstance(context.Background(), storage.InstanceRecord{ID: "fixture-instance", Name: "Fixture", CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	engine.ChatHistory = chathistory.NewRecorder(chathistory.NewStore(db, "fixture-instance"), engine.Getenv, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); engine.ChatHistory.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; db.Close() })
	return db
}

func TestOneBotHistoryBeforeWakeAndWhitelist(t *testing.T) {
	const fixtureGroup int64 = 42
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, map[string]string{
		chathistory.GroupWhitelistKey: strconv.FormatInt(fixtureGroup, 10), "GROUP_REPLY_ON_MENTION": "false",
	})
	enableHistoryTest(t, engine)
	adapter := NewAdapter(engine)
	srv := httptest.NewServer(http.HandlerFunc(adapter.Handler()))
	defer srv.Close()
	defer adapter.CloseConnections()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	event := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: fixtureGroup, UserID: 43, SelfID: 44, MessageID: 1, Time: 123,
		Message:  json.RawMessage(`[{"type":"text","data":{"text":"未经唤醒原文"}},{"type":"image","data":{"url":"https://media.invalid/private"}}]`),
		Messages: json.RawMessage(`["packed history must not be archived"]`),
	}
	if err := client.WriteJSON(event); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		records, err := engine.ChatHistory.Store.Export(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(records) > 0 {
			if len(records) != 1 || records[0].Content != "未经唤醒原文[image]" || records[0].OccurredAt.Unix() != 123 {
				t.Fatalf("wrong originals: %#v", records)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("unawakened message was not persisted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Check collection policy at the same ingress hook, including mock exclusion.
	c := &wsConnection{engine: engine}
	event.GroupID = 45
	event.MessageID = 2
	c.recordIncomingHistory(event)
	event.GroupID = fixtureGroup
	c.mock = true
	c.recordIncomingHistory(event)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	records, _ := engine.ChatHistory.Store.Export(ctx)
	if len(records) != 1 {
		t.Fatalf("nonwhitelisted or mock collection: %#v", records)
	}
}

func TestOneBotHistoryACKAndFailure(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			engine := newTestEngine(&mockLLMProvider{})
			enableHistoryTest(t, engine)
			result := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wire, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					result <- err
					return
				}
				c := newWSConnection(wire)
				c.engine = engine
				defer c.Close()
				readDone := make(chan struct{})
				go func() {
					defer close(readDone)
					_, data, err := wire.ReadMessage()
					if err == nil {
						c.handleAPIResponse(data)
					}
				}()
				_, err = c.SendActionAndWait(model.OneBotAction{Action: "send_private_msg", Params: map[string]any{"user_id": 42, "message": "sent original[CQ:image,file=https://media.invalid/ack-image]"}}, time.Second)
				<-readDone
				result <- err
			}))
			defer srv.Close()
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			var action model.OneBotAction
			if err := client.ReadJSON(&action); err != nil {
				t.Fatal(err)
			}
			status, code := "failed", 1400
			if accepted {
				status, code = "ok", 0
			}
			if err := client.WriteJSON(map[string]any{"status": status, "retcode": code, "echo": action.Echo, "data": map[string]any{"message_id": 7}}); err != nil {
				t.Fatal(err)
			}
			err = <-result
			if accepted != (err == nil) {
				t.Fatalf("ACK result %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := engine.ChatHistory.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			records, err := engine.ChatHistory.Store.Export(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !accepted && len(records) != 0 {
				t.Fatal("failed reply archived")
			}
			if accepted && (len(records) != 1 || records[0].DeliveryStatus != "delivered" || records[0].MessageID != "7" || records[0].Content != "sent original[image]") {
				t.Fatalf("ACK archive: %#v", records)
			}
		})
	}
}

type deliveryProbe struct {
	bus     *observation.Bus
	events  chan observation.Event
	request string
}

func observeDeliveries(t *testing.T, e *llm.Engine) *deliveryProbe {
	t.Helper()
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture-instance")
	p := &deliveryProbe{bus: observation.New(scope), events: make(chan observation.Event, 32)}
	if _, err := p.bus.ForOwner("fixture").Subscribe(func(ctx context.Context, ev observation.Event) error {
		select {
		case p.events <- ev:
		case <-ctx.Done():
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.InstallObservations(p.bus.Publisher())
	p.bus.Start()
	t.Cleanup(func() { scope.Cancel(); p.bus.Close(); scope.Wait() })
	return p
}

func (p *deliveryProbe) expect(t *testing.T, want observation.Kind) {
	t.Helper()
	select {
	case got := <-p.events:
		if p.request == "" {
			p.request = got.RequestID
		}
		if got.Type != want || got.RequestID == "" || got.RequestID != p.request {
			t.Fatalf("event %+v, want %s for %s", got, want, p.request)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no %s event", want)
	}
}

// A distinct, host-only Run is a FIFO barrier. No extra event from the turn
// may precede it, including an early success or a duplicate confirmation.
func (p *deliveryProbe) barrier(t *testing.T) {
	t.Helper()
	previous := p.request
	p.bus.Publisher().StartRun()
	p.request = ""
	p.expect(t, observation.RunStarted)
	if p.request == previous {
		t.Fatal("request ID reused")
	}
	p.request = previous
}

func (p *deliveryProbe) check(t *testing.T, toolSends []int, finalSends int) {
	t.Helper()
	p.expect(t, observation.RunStarted)
	for _, count := range toolSends {
		p.expect(t, observation.ToolInvoked)
		p.expect(t, observation.ToolCompleted)
		for range count {
			p.expect(t, observation.MessageSent)
		}
	}
	p.expect(t, observation.RunCompleted)
	for range finalSends {
		p.expect(t, observation.MessageSent)
	}
	p.barrier(t)
}

func TestOneBotMediaThenFinalACKEvents(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%v", rejected), func(t *testing.T) {
			var probe *deliveryProbe
			ack, sent := okACK, 1
			if rejected {
				ack, sent = map[string]any{"status": "failed", "retcode": 100, "wording": "permission denied"}, 0
			}
			got := runScriptedTurn(t, scriptedTurn{
				event:        model.OneBotEvent{SelfID: testBotID, UserID: testUserID, MessageID: 1, MessageType: "private", Message: json.RawMessage(`[{"type":"text","data":{"text":"start"}}]`)},
				toolCalls:    []core.ToolCall{toolCall("media", "send_message", map[string]any{"messages": []map[string]any{{"type": "file", "url": "https://example.invalid/fixture"}}})},
				finalContent: "fixture final", wantSends: 2, acks: map[int]map[string]any{0: ack},
				prepare: func(e *llm.Engine) { probe = observeDeliveries(t, e) },
			})
			if got.sent[0].Action != "upload_private_file" || got.sent[1].Action != "send_private_msg" {
				t.Fatalf("unexpected sends: %+v", got.sent)
			}
			probe.check(t, []int{sent}, 1)
		})
	}
}

func TestOneBotFinalACKEvents(t *testing.T) {
	for _, tc := range []struct {
		name string
		ack  map[string]any
		want int
	}{
		{"success", okACK, 1},
		{"rejection", map[string]any{"status": "failed", "retcode": 1400}, 0},
		{"timeout", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe *deliveryProbe
			runScriptedTurn(t, scriptedTurn{
				event:        model.OneBotEvent{SelfID: testBotID, UserID: testUserID, MessageID: 1, MessageType: "private", Message: json.RawMessage(`[{"type":"text","data":{"text":"start"}}]`)},
				finalContent: "fixture final", wantSends: 1, acks: map[int]map[string]any{0: tc.ack},
				prepare: func(e *llm.Engine) {
					if tc.ack == nil {
						e.Scope = newTestScopeWithEnv(t, map[string]string{"ONEBOT_ACTION_TIMEOUT": "500ms"})
					}
					probe = observeDeliveries(t, e)
				},
				beforeACK: func(int) { probe.check(t, nil, 0) },
			})
			for range tc.want {
				probe.expect(t, observation.MessageSent)
			}
			probe.barrier(t)
		})
	}
}

func TestOneBotSendHookCommitsOnceAfterACK(t *testing.T) {
	const userID int64 = 42
	const sessionKey = "private:42"
	const platformMessageID = "9000" // assigned by runScriptedTurn to its first send
	const text = "fixture tool delivery"
	for _, tc := range []struct {
		name string
		ack  map[string]any
		want int
	}{
		{name: "success", ack: okACK, want: 1},
		{name: "rejected", ack: map[string]any{"status": "failed", "retcode": 1400}},
		{name: "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var engine *llm.Engine
			var probe *deliveryProbe
			assertDelivery := func(want int) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if err := engine.ChatHistory.Flush(ctx); err != nil {
					t.Fatal(err)
				}
				records, err := engine.ChatHistory.Store.Export(ctx)
				if err != nil {
					t.Fatal(err)
				}
				archives := 0
				for _, record := range records {
					if record.Role == "assistant" {
						archives++
						if record.Content != text || record.DeliveryStatus != "delivered" || record.MessageID != platformMessageID {
							t.Errorf("unexpected assistant archive: %+v", record)
						}
					}
				}
				refs := 0
				for _, entry := range engine.Log().Snapshot() {
					if entry.TraceID == sessionKey && entry.MessageRefID != "" {
						refs++
						var ref logs.MessageRef
						if err := json.Unmarshal([]byte(entry.Content), &ref); err != nil || ref.MessageID != platformMessageID || ref.ToolLogID == 0 {
							t.Errorf("unexpected tool delivery reference: %s (err=%v)", entry.Content, err)
						}
					}
				}
				texts := assistantTexts(engine.SessionManager.GetOrCreate(sessionKey))
				if archives != want || refs != want || len(texts) != want || (want == 1 && texts[0] != text) {
					t.Errorf("delivery records=%d archives=%d assistant history=%q, want %d confirmed delivery", refs, archives, texts, want)
				}
			}
			got := runScriptedTurn(t, scriptedTurn{
				event: model.OneBotEvent{
					SelfID: 43, UserID: userID, MessageID: 1, MessageType: "private",
					Message: json.RawMessage(`[{"type":"text","data":{"text":"start fixture"}}]`),
				},
				toolCalls: []core.ToolCall{toolCall("fixture_send", "send_message", map[string]any{"messages": plainChain(text)})},
				// The model ends without text so the only wire send can be the tool's.
				finalContent: "",
				wantSends:    1,
				acks:         map[int]map[string]any{0: tc.ack},
				beforeACK: func(int) {
					assertDelivery(0)
					probe.expect(t, observation.RunStarted)
					probe.expect(t, observation.ToolInvoked)
					probe.expect(t, observation.ToolCompleted)
					// A second, host-only start is a FIFO barrier before we ACK.
					probe.barrier(t)
				},
				prepare: func(e *llm.Engine) {
					timeout := "5s"
					if tc.ack == nil {
						timeout = "500ms"
					}
					e.Scope = newTestScopeWithEnv(t, map[string]string{"ONEBOT_ACTION_TIMEOUT": timeout})
					e.Scope.Logger = logs.New("fixture-instance", "Fixture", 200)
					probe = observeDeliveries(t, e)
					enableHistoryTest(t, e)
					if err := e.InstallTools([]llm.ToolExecutor{e.ToolRegistry["send_message"], e.ToolRegistry["qq_extend_messages"]}, nil); err != nil {
						t.Fatal(err)
					}
					engine = e
				},
			})
			if _, sentText := bodyOf(t, got.sent[0]); got.sent[0].Action != "send_private_msg" || sentText != text {
				t.Errorf("unexpected wire action: %+v", got.sent[0])
			}
			if tc.want == 1 {
				probe.expect(t, observation.MessageSent)
			}
			probe.expect(t, observation.RunCompleted)
			assertDelivery(tc.want)
		})
	}
}

func TestOneBotHistoryImageDescriptionBindsToCollectedRow(t *testing.T) {
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, map[string]string{chathistory.GroupWhitelistKey: "42"})
	db := enableHistoryTest(t, engine)
	c := &wsConnection{engine: engine}
	// No platform message ID: re-recording would have created a second row.
	event := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: 42, UserID: 43,
		Message: json.RawMessage(`[{"type":"image","data":{"file":"x"}}]`)}
	event.HistoryID = c.recordIncomingHistory(event)
	if event.HistoryID == "" {
		t.Fatal("collected message has no archive ID")
	}
	c.attachHistoryImageDescription(event.HistoryID, event, "fixture description")
	// A group that is not collected has no ID, so nothing can be attached or inserted.
	other := event
	other.GroupID = 99
	other.HistoryID = c.recordIncomingHistory(other)
	c.attachHistoryImageDescription(other.HistoryID, other, "ghost")
	c.attachHistoryImageDescription(chathistory.RecordID(historyEventScope(other), "user", "7"), other, "ghost")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var rows int
	var content, description string
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*), MAX(content), MAX(image_description) FROM chat_history`).Scan(&rows, &content, &description); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || content != "[image]" || description != "fixture description" {
		t.Fatalf("rows=%d content=%q description=%q", rows, content, description)
	}
}

func TestOneBotHistoryRecordsActionModelNotLiveRoute(t *testing.T) {
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, map[string]string{chathistory.GroupWhitelistKey: "42"})
	db := enableHistoryTest(t, engine)
	c := &wsConnection{engine: engine}
	send := func(id, text, modelName string) {
		c.recordHistoryAction(model.OneBotAction{Action: "send_group_msg", Model: modelName,
			Params: map[string]any{"group_id": 42, "message": text}},
			oneBotAPIResponse{Data: json.RawMessage(`{"message_id":` + id + `}`)}, "delivered")
	}
	send("1", "generated", "pinned-model")
	send("2", "local status receipt", "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	rows, err := db.SQL.QueryContext(ctx, `SELECT message_id, model FROM chat_history`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, modelName string
		if err := rows.Scan(&id, &modelName); err != nil {
			t.Fatal(err)
		}
		got[id] = modelName
	}
	if got["1"] != "pinned-model" || got["2"] != "" {
		t.Fatalf("models = %v", got)
	}
}

func TestOneBotHistoryQuoteBackfillRespectsCollectionPolicy(t *testing.T) {
	env := map[string]string{chathistory.GroupWhitelistKey: "42"}
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, env)
	db := enableHistoryTest(t, engine)
	c := &wsConnection{engine: engine}
	event := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: 42, UserID: 43, MessageID: 5,
		Message: json.RawMessage(`[{"type":"image","data":{"file":"x"}}]`)}
	event.HistoryID = c.recordIncomingHistory(event)
	c.attachHistoryImageDescription(event.HistoryID, event, "original description")
	pre, preStop := context.WithTimeout(context.Background(), 3*time.Second)
	defer preStop()
	if err := engine.ChatHistory.Flush(pre); err != nil {
		t.Fatal(err)
	}
	// Collection stops; a later quote must not rewrite the old row.
	engine.Scope = newTestScopeWithEnv(t, map[string]string{chathistory.GroupWhitelistKey: ""})
	engine.ChatHistory = chathistory.NewRecorder(engine.ChatHistory.Store, engine.Getenv, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); engine.ChatHistory.Run(ctx) }()
	defer func() { cancel(); <-done }()
	c.attachHistoryImageDescription(chathistory.RecordID(historyEventScope(event), "user", "5"), event, "rewritten")
	flush, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if err := engine.ChatHistory.Flush(flush); err != nil {
		t.Fatal(err)
	}
	var description string
	if err := db.SQL.QueryRow(`SELECT image_description FROM chat_history`).Scan(&description); err != nil || description != "original description" {
		t.Fatalf("description = %q err=%v", description, err)
	}
}

func TestOneBotHistoryQuoteBackfillRequiresInboundAdmission(t *testing.T) {
	engine := newTestEngine(&mockLLMProvider{})
	engine.Scope = newTestScopeWithEnv(t, map[string]string{chathistory.GroupWhitelistKey: "42"})
	db := enableHistoryTest(t, engine)
	c := &wsConnection{engine: engine}
	original := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: 42, UserID: 43, MessageID: 5,
		Message: json.RawMessage(`[{"type":"image","data":{"file":"x"}}]`)}
	original.HistoryID = c.recordIncomingHistory(original)
	c.attachHistoryImageDescription(original.HistoryID, original, "original description")
	// The quoting message arrived while collection was off, so it has no
	// archive row; collection being re-enabled during vision changes nothing.
	quoting := model.OneBotEvent{PostType: "message", MessageType: "group", GroupID: 42, UserID: 43, MessageID: 6}
	c.attachQuotedHistoryImageDescription(quoting, "5", "rewritten")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var description string
	if err := db.SQL.QueryRow(`SELECT image_description FROM chat_history WHERE message_id = '5'`).Scan(&description); err != nil || description != "original description" {
		t.Fatalf("description = %q err=%v", description, err)
	}
	// An admitted quoting event may still credit the original image.
	quoting.HistoryID = "admitted"
	c.attachQuotedHistoryImageDescription(quoting, "5", "credited")
	if err := engine.ChatHistory.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL.QueryRow(`SELECT image_description FROM chat_history WHERE message_id = '5'`).Scan(&description); err != nil || description != "credited" {
		t.Fatalf("description = %q err=%v", description, err)
	}
}
