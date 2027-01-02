package onebot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

var _ core.ConfirmedMessageAdapter = (*Adapter)(nil)

// SendConfirmed sends one plain-text message on a unique live adapter
// connection and waits for the platform acknowledgement.
func (a *Adapter) SendConfirmed(ctx context.Context, msg core.OutgoingMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn := a.awarenessConnection()
	if conn == nil {
		return fmt.Errorf("没有唯一可用的 OneBot 连接")
	}
	id, err := strconv.ParseInt(msg.TargetID, 10, 64)
	if err != nil || id <= 0 || proactive.NormalizePlatform(msg.Platform) != "qq" ||
		strings.TrimSpace(msg.Content) == "" || len(msg.Attachments) > 0 {
		return fmt.Errorf("无效的 OneBot 文本消息")
	}
	var actionName, idKey string
	switch msg.MessageType {
	case "private":
		actionName, idKey = "send_private_msg", "user_id"
	case "group":
		actionName, idKey = "send_group_msg", "group_id"
	default:
		return fmt.Errorf("无效的 OneBot 会话类型")
	}
	action := model.OneBotAction{Action: actionName, Params: map[string]any{
		idKey:     id,
		"message": []tools.OneBotSegment{{Type: "text", Data: map[string]any{"text": msg.Content}}},
	}}
	echo, responses := conn.registerActionRequest(action.Action, "")
	defer conn.clearMessageRequest(echo, responses)
	action.Echo = echo
	data, err := json.Marshal(action)
	if err != nil {
		return err
	}
	if err := conn.writeDetachedMessage(ctx, data); err != nil {
		return err
	}
	response, err := conn.waitActionACK(action.Action, echo, responses, actionACKTimeout(conn.Scope), ctx)
	if err != nil {
		if response.Status == "failed" {
			return fmt.Errorf("OneBot 拒绝发送消息（retcode=%d）", response.RetCode)
		}
		return core.ErrDeliveryUnconfirmed
	}
	// Detached sends have no conversation turn, foreground message references,
	// or chat transcript; the scheduler owns their execution history.
	return nil
}

func (c *wsConnection) writeDetachedMessage(ctx context.Context, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.Context().Err(); err != nil {
		return err
	}
	if c.conn == nil || c.isClosed() {
		return fmt.Errorf("OneBot 连接已关闭")
	}
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("无法准备 OneBot 发送")
	}
	defer c.conn.SetWriteDeadline(time.Time{})
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return core.ErrDeliveryUnconfirmed
	}
	return nil
}
