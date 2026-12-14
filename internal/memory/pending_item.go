package memory

import (
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// CompletedTurn is supplied only after confirmed history commit or terminal
// silence. A silence without stay_silent is not an extraction source.
type CompletedTurn struct {
	Owner                                   string
	OwnerType                               OwnerType
	Route                                   core.RouteContext
	GroupID                                 string
	Source                                  GroupMessage
	UserText, Reply                         string
	Mock, Temporary                         bool
	Silent, StaySilentCalled, MemoryWritten bool
}

func (t CompletedTurn) PendingItems() []PendingExtractionItem {
	if t.Mock || t.Temporary || t.MemoryWritten || strings.TrimSpace(t.UserText) == "" || (t.Silent && !t.StaySilentCalled) {
		return nil
	}
	reply := t.Reply
	if t.Silent && reply == "" {
		reply = "[stay_silent]"
	}
	user := PendingExtractionItem{Owner: t.Owner, OwnerType: t.OwnerType, ScopeType: ScopePrivate, Route: t.Route}
	text := t.UserText
	if t.GroupID != "" {
		user.OwnerType, user.ScopeType, user.GroupID = OwnerGroup, ScopeGroup, t.GroupID
		user.SpeakerID, user.SpeakerName, user.MessageID = t.Source.SenderID, t.Source.Sender, t.Source.MessageID
		text = t.Source.Content
	}
	assistant := user
	if t.GroupID != "" {
		user.ImageDescription, user.MediaDescription = t.Source.ImageDescription, t.Source.MediaDescription
	}
	user.Message = core.ChatMessage{Role: core.RoleUser, Content: text}
	assistant.Message = core.ChatMessage{Role: core.RoleAssistant, Content: reply}
	return []PendingExtractionItem{user, assistant}
}

// PendingExtractionItem retains source and route until the session batch is ready.
type PendingExtractionItem struct {
	Owner            string            // 主键字符串（userID 或 "group:<群号>"）
	OwnerType        OwnerType         // 区分人 / 群
	ScopeType        ScopeType         // 作用域：private 或 group
	GroupID          string            // 群号（ScopeType == ScopeGroup 时）
	SpeakerID        string            // 发言者真实 QQ 号（受信任元数据）
	SpeakerName      string            // 发言者称呼或昵称
	Route            core.RouteContext // 自动提取模型所使用的群级路由
	Message          core.ChatMessage  // 消息内容（user 或 assistant）
	MessageID        string            // 平台消息唯一 ID（用于溯源与幂等）
	ImageDescription string            // 适配器传入的识图结果，与用户文字分开传递
	MediaDescription string            // 适配器传入的音视频转述结果，与用户文字分开传递
}
