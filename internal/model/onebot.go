package model

import "encoding/json"

// OneBotSender contains the best-effort sender metadata attached to OneBot v11
// message events. Implementations may omit fields or return cached values.
type OneBotSender struct {
	UserID   int64  `json:"user_id,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Card     string `json:"card,omitempty"`
	Sex      string `json:"sex,omitempty"`
	Age      int32  `json:"age,omitempty"`
	Area     string `json:"area,omitempty"`
	Level    string `json:"level,omitempty"`
	Role     string `json:"role,omitempty"`
	Title    string `json:"title,omitempty"`
}

type OneBotEvent struct {
	Time          int64           `json:"time,omitempty"`
	TargetID      int64           `json:"target_id,omitempty"`
	PokeID        string          `json:"-"` // Assigned only after validating an inbound poke notice.
	SelfID        int64           `json:"self_id"`
	PostType      string          `json:"post_type"`
	MetaEventType string          `json:"meta_event_type,omitempty"`
	NoticeType    string          `json:"notice_type,omitempty"`
	SubType       string          `json:"sub_type,omitempty"`
	OperatorID    int64           `json:"operator_id,omitempty"`
	MessageType   string          `json:"message_type,omitempty"`
	GroupID       int64           `json:"group_id,omitempty"`
	UserID        int64           `json:"user_id,omitempty"`
	Sender        *OneBotSender   `json:"sender,omitempty"`
	Message       json.RawMessage `json:"message,omitempty"`
	File          json.RawMessage `json:"file,omitempty"` // group_upload / offline_file notice metadata.
	// Messages is an optional extension used by FrostAgent adapters to pass
	// continuous user message contexts in one event. Each item may be a OneBot
	// message segment array or a plain string.
	Messages  json.RawMessage `json:"messages,omitempty"`
	MessageID int32           `json:"message_id,omitempty"`
	// HistoryID is the chat archive row of this inbound message, set locally once
	// it was collected so later stages can annotate exactly that row.
	HistoryID string `json:"-"`
	// IsAdmin records whether the sender matched the instance's bot admin list at intake.
	IsAdmin bool `json:"-"`
}

type OneBotAction struct {
	Action string      `json:"action"`
	Params interface{} `json:"params,omitempty"`
	Echo   string      `json:"echo,omitempty"`
	// TempChat is local metadata, never sent to the platform. It marks an action
	// produced by a /tempchat run, whose messages stay out of the chat archive and
	// are recorded with the context that run disabled.
	TempChat *TempChatOrigin `json:"-"`
	// Model is local archive metadata: the dialogue model that generated this
	// message, resolved from the snapshot pinned when the turn started. Empty for
	// locally formatted receipts. It is never sent to the platform.
	Model string `json:"-"`
}

// TempChatOrigin describes which context a /tempchat run disabled.
type TempChatOrigin struct {
	NoPersonality bool
	NoMemory      bool
}
