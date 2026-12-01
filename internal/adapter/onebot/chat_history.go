package onebot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
)

// historyMessageText renders a message for compact display. Forward segments stay
// placeholders, so read_forward pages keep their layer-by-layer contract.
func historyMessageText(raw json.RawMessage) (string, string) {
	return historyText(raw, false)
}

// historyArchiveText is the chat archive rendering, which also expands forwards
// the platform embedded in the event.
func historyArchiveText(raw json.RawMessage) (string, string) {
	return historyText(raw, true)
}

func historyText(raw json.RawMessage, expandForward bool) (string, string) {
	var message string
	if json.Unmarshal(raw, &message) == nil {
		return historyCQText(message)
	}
	var text strings.Builder
	replyTo := ""
	for _, part := range ParseMessageSegments(raw) {
		switch part.Type {
		case "text":
			value, _ := part.Data["text"].(string)
			text.WriteString(value)
		case "reply":
			replyTo = fmt.Sprint(part.Data["id"])
		case "at":
			text.WriteString("[@" + fmt.Sprint(part.Data["qq"]) + "]")
		case "forward":
			text.WriteString("[forward]")
			if expandForward {
				text.WriteString(historyInlineForwardText(part.Data["content"]))
			}
		default:
			text.WriteString("[" + part.Type + "]")
		}
	}
	return text.String(), replyTo
}

// recordIncomingHistory archives an inbound message and returns its archive ID,
// or "" when it was not collected.
func (c *wsConnection) recordIncomingHistory(event model.OneBotEvent) string {
	if c.mock || c.engine == nil || c.engine.ChatHistory == nil || event.PostType != "message" {
		return ""
	}
	if event.UserID <= 0 || (event.MessageType == "group" && event.GroupID <= 0) {
		return ""
	}
	target := strconv.FormatInt(event.UserID, 10)
	if event.MessageType == "group" {
		target = strconv.FormatInt(event.GroupID, 10)
	}
	if !c.engine.ChatHistory.Allowed(historyEventScope(event)) {
		return ""
	}
	text, replyTo := historyArchiveText(event.Message)
	record := chathistory.Record{
		Scope:    chathistory.Scope{Platform: "qq", MessageType: event.MessageType, TargetID: target},
		SenderID: strconv.FormatInt(event.UserID, 10), Role: "user", Content: text,
		ReplyTo: replyTo, DeliveryStatus: "received",
	}
	if event.MessageID != 0 {
		record.MessageID = strconv.FormatInt(int64(event.MessageID), 10)
	}
	if event.Time > 0 {
		record.OccurredAt = time.Unix(event.Time, 0).UTC()
	}
	if event.Sender != nil {
		record.SenderName = event.Sender.Nickname
		if event.Sender.Card != "" {
			record.SenderName = event.Sender.Card
		}
	}
	id, _ := c.engine.ChatHistory.RecordWithID(record)
	return id
}

func (c *wsConnection) recordHistoryAction(action model.OneBotAction, response oneBotAPIResponse, status string) {
	// A temporary conversation never enters the chat archive.
	if c.mock || c.engine == nil || c.engine.ChatHistory == nil || action.TempChat != nil {
		return
	}
	switch action.Action {
	case "send_msg", "send_group_msg", "send_private_msg", "send_group_forward_msg", "send_private_forward_msg", "send_forward_msg", "forward_group_single_msg", "forward_friend_single_msg":
	default:
		return
	}
	data, err := json.Marshal(action.Params)
	if err != nil {
		return
	}
	var params struct {
		GroupID    json.RawMessage `json:"group_id"`
		UserID     json.RawMessage `json:"user_id"`
		Message    json.RawMessage `json:"message"`
		Messages   json.RawMessage `json:"messages"`
		MessageID  json.RawMessage `json:"message_id"`
		AutoEscape bool            `json:"auto_escape"`
	}
	if json.Unmarshal(data, &params) != nil {
		return
	}
	kind, target := "private", historyRawID(params.UserID)
	if id := historyRawID(params.GroupID); id != "" && id != "0" {
		kind, target = "group", id
	}
	var text, replyTo, literal string
	if params.AutoEscape && json.Unmarshal(params.Message, &literal) == nil {
		text = literal
	} else {
		text, replyTo = historyArchiveText(params.Message)
	}
	if len(params.Messages) > 0 {
		text += historyForwardText(params.Messages)
	} else if id := historyRawID(params.MessageID); id != "" {
		text += "[转发消息 " + id + "]"
	}
	var result struct {
		MessageID json.RawMessage `json:"message_id"`
	}
	_ = json.Unmarshal(response.Data, &result)
	c.engine.ChatHistory.Record(chathistory.Record{
		Scope:     chathistory.Scope{Platform: "qq", MessageType: kind, TargetID: target},
		MessageID: historyRawID(result.MessageID), SenderName: c.engine.Getenv("BOT_NAME"),
		Role: "assistant", Content: text, ReplyTo: replyTo, DeliveryStatus: status,
		Model: action.Model,
	})
}

func historyRawID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

func historyEventScope(event model.OneBotEvent) chathistory.Scope {
	target := strconv.FormatInt(event.UserID, 10)
	if event.MessageType == "group" {
		target = strconv.FormatInt(event.GroupID, 10)
	}
	return chathistory.Scope{Platform: "qq", MessageType: event.MessageType, TargetID: target}
}

// attachHistoryImageDescription annotates one archived inbound row in this
// event's own conversation. Rows that were never collected stay absent.
func (c *wsConnection) attachHistoryImageDescription(id string, event model.OneBotEvent, description string) {
	if c.mock || c.engine == nil || c.engine.ChatHistory == nil || id == "" || event.UserID <= 0 ||
		(event.MessageType == "group" && event.GroupID <= 0) {
		return
	}
	// Collection must still be admitted for this event: after a conversation is
	// removed from the whitelist a later quote may not rewrite old rows.
	scope := historyEventScope(event)
	if c.engine.ChatHistory.Allowed(scope) {
		c.engine.ChatHistory.AttachImageDescription(scope, id, description)
	}
}

// dialogueArchiveModel names the dialogue model of the route snapshot pinned
// when the turn started, so a route switch during generation cannot rewrite
// which model produced an already generated reply.
func dialogueArchiveModel(snapshot *modelrouter.Snapshot, scope modelrouter.Scope) string {
	if snapshot == nil {
		return ""
	}
	target, err := snapshot.Resolve(modelrouter.WorkloadDialogue, scope)
	if err != nil {
		return ""
	}
	return target.UpstreamModel
}

// attachQuotedHistoryImageDescription credits the originally archived image a
// message quotes. Only an event the collection policy admitted at inbound time
// may do so: a conversation that was not being collected when the quote
// arrived must not rewrite old rows, even if collection resumed meanwhile.
func (c *wsConnection) attachQuotedHistoryImageDescription(event model.OneBotEvent, quotedMessageID, description string) {
	if event.HistoryID == "" || quotedMessageID == "" {
		return
	}
	c.attachHistoryImageDescription(chathistory.RecordID(historyEventScope(event), "user", quotedMessageID), event, description)
}

// finalReplyArchiveModel resolves the model recorded for a final reply; tests
// replace it to observe which sends carry a model.
var finalReplyArchiveModel = dialogueArchiveModel
