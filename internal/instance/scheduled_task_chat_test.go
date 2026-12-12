package instance

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/gorilla/websocket"
)

func TestQQChatScheduledTaskTool(t *testing.T) {
	const (
		toolName      = "create_scheduled_task"
		callID        = "fixture-create-reminder"
		adminRequest  = "请在指定时间提醒我查看日程（管理员测试）"
		memberRequest = "请在指定时间提醒我查看日程（普通用户测试）"
		memberReply   = "普通用户未获得定时任务工具"
		reminder      = "查看日程"
		controlToken  = "synthetic-schedule-chat-control-token"
	)
	runAt := time.Now().UTC().Truncate(time.Second).Add(24 * time.Hour)
	arguments, err := json.Marshal(map[string]string{
		"name": "fixture reminder", "kind": "message", "run_at": runAt.Format(time.RFC3339), "timezone": "Asia/Shanghai", "content": reminder,
	})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request struct {
			Messages []struct {
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"tool_call_id"`
			} `json:"messages"`
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode model request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply := func(message map[string]any, reason string) {
			w.Header().Set("Content-Type", "application/json")
			message["role"] = "assistant"
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": reason}}})
		}
		if strings.Contains(string(body), "Security Gateway") {
			reply(map[string]any{"content": `{"category":"none","risk_level":"none","intent":"benign","confidence":0.99}`}, "stop")
			return
		}
		var hasTool bool
		for _, tool := range request.Tools {
			hasTool = hasTool || tool.Function.Name == toolName
		}
		for _, message := range request.Messages {
			if message.Role == "tool" && message.ToolCallID == callID {
				var output string
				if err := json.Unmarshal(message.Content, &output); err != nil || !strings.Contains(output, "已创建定时任务") {
					t.Errorf("model did not receive a successful tool result: %s (%v)", message.Content, err)
				}
				reply(map[string]any{"content": output}, "stop")
				return
			}
		}
		switch {
		case strings.Contains(string(body), adminRequest):
			if !hasTool {
				t.Error("administrator's model request did not expose create_scheduled_task")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reply(map[string]any{"tool_calls": []any{map[string]any{
				"id": callID, "type": "function", "function": map[string]any{"name": toolName, "arguments": string(arguments)},
			}}}, "tool_calls")
		case strings.Contains(string(body), memberRequest):
			if hasTool {
				t.Error("ordinary user's model request exposed create_scheduled_task")
			}
			reply(map[string]any{"content": memberReply}, "stop")
		default:
			t.Error("unexpected dialogue model request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer upstream.Close()

	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": controlToken})
	info := create(t, m, "scheduled chat fixture")
	if err := m.instances[info.ID].config.Update("ADMIN_QQ_IDS", "1", false); err != nil {
		t.Fatal(err)
	}
	configureRouter(t, m, info.ID, upstream.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	defer server.Close()
	path := "/instances/" + info.ID
	ws, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+path+"/ws/onebot", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	chat := func(userID, messageID int, text string) string {
		t.Helper()
		if err := ws.WriteJSON(map[string]any{
			"post_type": "message", "message_type": "private", "self_id": 2, "user_id": userID, "message_id": messageID,
			"message": []any{map[string]any{"type": "text", "data": map[string]string{"text": text}}},
			"sender":  map[string]any{"user_id": userID, "nickname": "fixture sender"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := ws.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for {
			var action struct {
				Action string          `json:"action"`
				Echo   string          `json:"echo"`
				Params json.RawMessage `json:"params"`
			}
			if err := ws.ReadJSON(&action); err != nil {
				t.Fatal(err)
			}
			if err := ws.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]int{"message_id": messageID + 100}}); err != nil {
				t.Fatal(err)
			}
			if action.Action == "set_input_status" {
				continue
			}
			var params struct {
				UserID  string `json:"user_id"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(action.Params, &params); action.Action != "send_private_msg" || err != nil || params.UserID != strconv.Itoa(userID) {
				t.Fatalf("unexpected OneBot response: %s %s (%v)", action.Action, action.Params, err)
			}
			return params.Message
		}
	}
	if got := chat(3, 10, memberRequest); got != memberReply {
		t.Fatalf("ordinary user's reply: %q", got)
	}
	confirmation := chat(1, 11, adminRequest)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+scheduledtasks.Path, nil)
	req.Header.Set("Authorization", "Bearer "+controlToken)
	response := httptest.NewRecorder()
	m.ServeHTTP(response, req)
	var tasks []scheduledtasks.Task
	if err := json.Unmarshal(response.Body.Bytes(), &tasks); response.Code != http.StatusOK || err != nil || len(tasks) != 1 {
		t.Fatalf("expected just the administrator's task: %d %s (%v)", response.Code, response.Body, err)
	}
	task := tasks[0]
	if task.Platform != "qq" || task.AdapterID != "onebot" || task.MessageType != "private" || task.TargetID != "1" ||
		!task.Enabled || task.Kind != "message" || task.Content != reminder || task.Timezone != "Asia/Shanghai" || task.NextRunAt == nil || !task.NextRunAt.Equal(runAt) {
		t.Fatalf("unexpected persisted reminder: %+v", task)
	}
	if !strings.Contains(confirmation, task.ID) || !strings.Contains(confirmation, "Asia/Shanghai") {
		t.Fatalf("QQ confirmation does not identify the saved task and timezone: %q", confirmation)
	}
}
