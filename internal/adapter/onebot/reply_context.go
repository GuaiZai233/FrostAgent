package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/quotetrace"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	replyLookupTimeout      = time.Second
	defaultActionACKTimeout = 10 * time.Second
)

func actionACKTimeout(scopes ...*runtimescope.Scope) time.Duration {
	scope := runtimescope.First(scopes)
	if s := strings.TrimSpace(scope.Getenv("ONEBOT_ACTION_TIMEOUT")); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return defaultActionACKTimeout
}

type oneBotAPIResponse struct {
	PostType string          `json:"post_type"`
	Status   string          `json:"status"`
	RetCode  int             `json:"retcode"`
	Data     json.RawMessage `json:"data"`
	Echo     json.RawMessage `json:"echo"`
	Message  string          `json:"message"`
	Wording  string          `json:"wording"`
}

// SendActionAndWait sends a OneBot action and waits for the matching ACK response (via echo).
// It distinguishes between websocket write failures, platform ACK timeout, and platform errors (retcode != 0).
func (c *wsConnection) SendActionAndWait(action model.OneBotAction, timeout time.Duration) (oneBotAPIResponse, error) {
	return c.sendActionAndWaitTurn(action, timeout, nil)
}

func (c *wsConnection) sendActionAndWaitTurn(action model.OneBotAction, timeout time.Duration, turn *llm.SessionTurn, recheck ...func() error) (oneBotAPIResponse, error) {
	return c.sendActionAndWaitContext(action, timeout, turn, turn.Context(), recheck...)
}

func (c *wsConnection) sendActionAndWaitContext(action model.OneBotAction, timeout time.Duration, turn *llm.SessionTurn, ctx context.Context, recheck ...func() error) (result oneBotAPIResponse, resultErr error) {
	if err := ctx.Err(); err != nil {
		return oneBotAPIResponse{}, err
	}
	if c == nil || c.conn == nil {
		return oneBotAPIResponse{}, fmt.Errorf("websocket connection is nil")
	}
	if timeout <= 0 {
		timeout = defaultActionACKTimeout
	}

	echo, responseChannel := c.registerActionRequest(action.Action, action.Echo)
	action.Echo = echo

	actionBytes, err := json.Marshal(action)
	if err != nil {
		c.clearMessageRequest(echo, responseChannel)
		return oneBotAPIResponse{}, fmt.Errorf("marshal action failed: %w", err)
	}

	var checked func() error
	if len(recheck) > 0 {
		checked = recheck[0]
	}
	key, pending, writeErr := c.writeTurnMessagePending(websocket.TextMessage, actionBytes, turn, checked)
	defer func() { c.finishOutgoingError(key, pending, resultErr) }()
	if writeErr != nil {
		c.clearMessageRequest(echo, responseChannel)
		var refused *writeRefusedError
		if errors.As(writeErr, &refused) {
			// Deterministic pre-write rejection: report it like a platform refusal.
			return oneBotAPIResponse{Status: "failed", RetCode: 403}, refused.cause
		}
		return oneBotAPIResponse{}, fmt.Errorf("websocket write failed: %w", writeErr)
	}
	response, err := c.waitActionACK(action.Action, echo, responseChannel, timeout, ctx)
	if err == nil {
		c.recordHistoryAction(action, response, "delivered")
	}
	return response, err
}

func (c *wsConnection) waitActionACK(actionName string, echo string, responseChannel chan oneBotAPIResponse, timeout time.Duration, ctx context.Context) (oneBotAPIResponse, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	defer c.clearMessageRequest(echo, responseChannel)
	response, err := waitActionResponse(ctx, c.Context(), responseChannel, timer.C, func() { c.clearMessageRequest(echo, responseChannel) })
	if err != nil {
		if err == context.DeadlineExceeded {
			err = fmt.Errorf("action %s timeout after %v (echo=%s): %w", actionName, timeout, echo, err)
		}
		return response, err
	}
	if response.RetCode != 0 || response.Status != "ok" {
		detail := strings.TrimSpace(response.Wording)
		if detail == "" {
			detail = strings.TrimSpace(response.Message)
		}
		if detail == "" {
			detail = fmt.Sprintf("retcode=%d", response.RetCode)
		}
		cause := fmt.Errorf("onebot api error: status=%q retcode=%d %s", response.Status, response.RetCode, detail)
		if actionACKRejected(response) {
			return response, core.NewToolFailure(core.ToolRejected, "", cause)
		}
		return response, cause
	}
	return response, nil
}

// Async or malformed acknowledgements do not prove that the action failed.
func actionACKRejected(response oneBotAPIResponse) bool {
	return response.Status == "failed" && response.RetCode != 0
}

func waitActionResponse(turnCtx, connCtx context.Context, responses <-chan oneBotAPIResponse, timeout <-chan time.Time, detach func()) (oneBotAPIResponse, error) {
	var err error
	select {
	case response := <-responses:
		return response, nil
	case <-turnCtx.Done():
		err = turnCtx.Err()
	case <-connCtx.Done():
		err = connCtx.Err()
	case <-timeout:
		err = context.DeadlineExceeded
	}
	// Detach under the response dispatcher lock, then prefer any ACK already
	// confirmed at cancellation. Unacknowledged operations remain unknown.
	detach()
	select {
	case response := <-responses:
		return response, nil
	default:
		return oneBotAPIResponse{}, err
	}
}

func (c *wsConnection) registerActionRequest(actionName, existingEcho string) (string, chan oneBotAPIResponse) {
	c.messageMu.Lock()
	defer c.messageMu.Unlock()
	if c.pendingMessage == nil {
		c.pendingMessage = make(map[string]chan oneBotAPIResponse)
	}
	c.nextMessageEcho++
	var echo string
	if existingEcho != "" && !strings.HasPrefix(existingEcho, "echo_") {
		echo = existingEcho
	} else {
		echo = fmt.Sprintf("frost_action_%s_%d", actionName, c.nextMessageEcho)
	}
	responseChannel := make(chan oneBotAPIResponse, 1)
	c.pendingMessage[echo] = responseChannel
	return echo, responseChannel
}

type resolvedReplyContext struct {
	Prompt      string
	MentionsBot bool
	MessageID   string
	SessionID   string
	Segments    []content.MessageSegment
	ParentID    int64
	SenderID    int64
	Ancestors   []resolvedReplyContext
}

type oneBotMessageData struct {
	Time        int64               `json:"time"`
	MessageType string              `json:"message_type"`
	MessageID   int64               `json:"message_id"`
	RealID      int64               `json:"real_id"`
	GroupID     int64               `json:"group_id"`
	UserID      int64               `json:"user_id"`
	TargetID    any                 `json:"target_id"`
	PeerID      any                 `json:"peer_id"`
	Sender      *model.OneBotSender `json:"sender"`
	Message     json.RawMessage     `json:"message"`
}

// lookupReplyContext follows an in-session reply chain through OneBot get_msg.
// Each lookup has a one-second bound; stale or unsupported history ends the chain.
func (c *wsConnection) lookupReplyContext(event model.OneBotEvent) resolvedReplyContext {
	messageID, ok := replyMessageID(event)
	if !ok || c == nil {
		return resolvedReplyContext{}
	}
	depth := quotetrace.Depth(c.Scope.Getenv)
	if depth == 0 {
		return resolvedReplyContext{}
	}
	seen := map[int64]struct{}{int64(event.MessageID): {}}
	chain := make([]resolvedReplyContext, 0, depth)
	for len(chain) < depth && messageID != 0 {
		if _, exists := seen[messageID]; exists {
			break
		}
		seen[messageID] = struct{}{}
		resolved := c.lookupMessageContext(c.Context(), event, messageID)
		if resolved.MessageID == "" {
			break
		}
		chain = append(chain, resolved)
		messageID = resolved.ParentID
	}
	if len(chain) == 0 {
		return resolvedReplyContext{}
	}
	first := chain[0]
	first.Ancestors = chain[1:]
	return first
}

func (r resolvedReplyContext) promptWithAncestors() string {
	if len(r.Ancestors) == 0 {
		return r.Prompt
	}
	messages := make([]json.RawMessage, 0, 1+len(r.Ancestors))
	messages = append(messages, json.RawMessage(r.Prompt))
	for _, ancestor := range r.Ancestors {
		messages = append(messages, json.RawMessage(ancestor.Prompt))
	}
	prompt, err := json.Marshal(map[string]any{"quoted_messages": messages})
	if err != nil {
		return r.Prompt
	}
	return string(prompt)
}

func (c *wsConnection) lookupMessageContext(ctx context.Context, event model.OneBotEvent, messageID int64) resolvedReplyContext {
	if c == nil {
		return resolvedReplyContext{}
	}
	echo, responseChannel := c.registerMessageRequest(messageID)
	action, err := json.Marshal(model.OneBotAction{
		Action: "get_msg",
		Params: map[string]interface{}{"message_id": messageID},
		Echo:   echo,
	})
	if err != nil {
		c.clearMessageRequest(echo, responseChannel)
		c.logReplyLookupFailure(messageID, fmt.Sprintf("构造查询失败: %v", err))
		return resolvedReplyContext{}
	}
	if err := c.WriteMessage(websocket.TextMessage, action); err != nil {
		c.clearMessageRequest(echo, responseChannel)
		c.logReplyLookupFailure(messageID, fmt.Sprintf("发送查询失败: %v", err))
		return resolvedReplyContext{}
	}

	timer := time.NewTimer(replyLookupTimeout)
	defer timer.Stop()
	select {
	case response := <-responseChannel:
		return c.resolveReplyResponse(event, messageID, response)
	case <-timer.C:
		c.clearMessageRequest(echo, responseChannel)
		c.logReplyLookupFailure(messageID, "查询超时")
		return resolvedReplyContext{}
	case <-ctx.Done():
		c.clearMessageRequest(echo, responseChannel)
		c.logReplyLookupFailure(messageID, fmt.Sprintf("查询取消: %v", ctx.Err()))
		return resolvedReplyContext{}
	}
}

func (c *wsConnection) registerMessageRequest(messageID int64) (string, chan oneBotAPIResponse) {
	c.messageMu.Lock()
	defer c.messageMu.Unlock()
	if c.pendingMessage == nil {
		c.pendingMessage = make(map[string]chan oneBotAPIResponse)
	}
	c.nextMessageEcho++
	echo := fmt.Sprintf("frost_get_msg_%d_%d", messageID, c.nextMessageEcho)
	responseChannel := make(chan oneBotAPIResponse, 1)
	c.pendingMessage[echo] = responseChannel
	return echo, responseChannel
}

func (c *wsConnection) clearMessageRequest(echo string, expected chan oneBotAPIResponse) {
	c.messageMu.Lock()
	defer c.messageMu.Unlock()
	if c.pendingMessage[echo] == expected {
		delete(c.pendingMessage, echo)
	}
}

func (c *wsConnection) deliverMessageResponse(echo string, response oneBotAPIResponse) bool {
	c.messageMu.Lock()
	responseChannel, ok := c.pendingMessage[echo]
	if ok {
		delete(c.pendingMessage, echo)
		responseChannel <- response
	}
	c.messageMu.Unlock()
	if !ok {
		return false
	}
	return true
}

func (c *wsConnection) resolveReplyResponse(event model.OneBotEvent, messageID int64, response oneBotAPIResponse) resolvedReplyContext {
	if response.RetCode != 0 || (response.Status != "" && response.Status != "ok") {
		detail := strings.TrimSpace(response.Wording)
		if detail == "" {
			detail = strings.TrimSpace(response.Message)
		}
		c.logReplyLookupFailure(messageID, fmt.Sprintf("retcode=%d %s", response.RetCode, detail))
		return resolvedReplyContext{}
	}

	var data oneBotMessageData
	if err := json.Unmarshal(response.Data, &data); err != nil {
		c.logReplyLookupFailure(messageID, fmt.Sprintf("解析响应失败: %v", err))
		return resolvedReplyContext{}
	}
	if data.MessageID != 0 && data.MessageID != messageID {
		c.logReplyLookupFailure(messageID, fmt.Sprintf("响应消息 ID 不匹配: %d", data.MessageID))
		return resolvedReplyContext{}
	}
	if !c.replyMessageMatchesEvent(event, messageID, data) {
		c.logReplyLookupFailure(messageID, "引用消息不属于当前会话")
		return resolvedReplyContext{}
	}

	c.rememberMessageSession(messageID, historyKey(event))

	segments := c.resolveLocalImageSegments(ParseMessageSegments(data.Message))
	visibleText := extractUserText(segments)
	context := map[string]interface{}{
		"message_id": messageID,
		"message":    visibleText,
	}
	if data.Time != 0 {
		context["time"] = data.Time
	}
	if data.MessageType != "" {
		context["message_type"] = data.MessageType
	}
	if data.GroupID != 0 {
		context["group_id"] = data.GroupID
	}
	if sender := senderContext(model.OneBotEvent{UserID: data.UserID, Sender: data.Sender}); len(sender) > 0 {
		context["sender"] = sender
	}
	prompt, err := json.Marshal(context)
	if err != nil {
		c.logReplyLookupFailure(messageID, fmt.Sprintf("构造引用上下文失败: %v", err))
		return resolvedReplyContext{}
	}

	return resolvedReplyContext{
		Prompt:      string(prompt),
		MentionsBot: rawMessageMentionsBot(data.Message, configuredBotNames(c.Scope)),
		MessageID:   strconv.FormatInt(messageID, 10),
		SessionID:   historyKey(event),
		Segments:    segments,
		ParentID:    replyMessageIDFromRaw(data.Message),
		SenderID:    replySenderID(data),
	}
}

func (c *wsConnection) replyMessageMatchesEvent(event model.OneBotEvent, messageID int64, data oneBotMessageData) bool {
	switch event.MessageType {
	case "group":
		if data.MessageType != "" && data.MessageType != "group" {
			return false
		}
		if data.GroupID != 0 {
			return data.GroupID == event.GroupID
		}
		return c.messageSessionMatches(messageID, historyKey(event))
	case "private":
		if data.GroupID != 0 || (data.MessageType != "" && data.MessageType != "private") {
			return false
		}
		if peerID, ok := privateMessagePeer(event.SelfID, data); ok {
			return peerID == event.UserID
		}
		return c.messageSessionMatches(messageID, historyKey(event))
	default:
		return false
	}
}

// replySenderID returns the sender of a get_msg response. OneBot v11 carries it
// in sender.user_id; a top-level user_id is accepted as a fallback.
func replySenderID(data oneBotMessageData) int64 {
	if data.UserID != 0 {
		return data.UserID
	}
	if data.Sender != nil {
		return data.Sender.UserID
	}
	return 0
}

func privateMessagePeer(selfID int64, data oneBotMessageData) (int64, bool) {
	if data.PeerID != nil {
		peerID, ok := numericMessageID(data.PeerID)
		if !ok || peerID == 0 {
			return 0, true
		}
		return peerID, true
	}

	senderID := data.UserID
	if senderID == 0 && data.Sender != nil {
		senderID = data.Sender.UserID
	}
	if data.TargetID != nil {
		targetID, ok := numericMessageID(data.TargetID)
		if !ok || targetID == 0 {
			return 0, true
		}
		switch {
		case senderID == selfID:
			return targetID, true
		case targetID == selfID && senderID != 0:
			return senderID, true
		case targetID == senderID && senderID != selfID:
			return senderID, true
		default:
			return 0, true
		}
	}
	if senderID != 0 && senderID != selfID {
		return senderID, true
	}
	return 0, false
}

func (c *wsConnection) rememberMessageSession(messageID int64, sessionID string) {
	if c == nil || messageID == 0 || sessionID == "" {
		return
	}
	c.messageSessionMu.Lock()
	defer c.messageSessionMu.Unlock()
	if c.messageSessions == nil {
		c.messageSessions = make(map[int64]string)
	}
	if existing, ok := c.messageSessions[messageID]; ok {
		if existing != sessionID {
			c.messageSessions[messageID] = ""
		}
		return
	}
	c.messageSessions[messageID] = sessionID
	c.messageSessionOrder = append(c.messageSessionOrder, messageID)
	for len(c.messageSessionOrder) > maxTrustedMessageSessions {
		oldest := c.messageSessionOrder[0]
		c.messageSessionOrder = c.messageSessionOrder[1:]
		delete(c.messageSessions, oldest)
		delete(c.ownMessageSessions, oldest)
	}
}

func (c *wsConnection) messageSessionMatches(messageID int64, sessionID string) bool {
	if c == nil || messageID == 0 || sessionID == "" {
		return false
	}
	c.messageSessionMu.Lock()
	defer c.messageSessionMu.Unlock()
	return c.messageSessions[messageID] == sessionID
}

func (c *wsConnection) rememberActionMessageSession(response oneBotAPIResponse, sessionID string) {
	var data map[string]any
	if c == nil || json.Unmarshal(response.Data, &data) != nil {
		return
	}
	if messageID, ok := numericMessageID(data["message_id"]); ok {
		c.rememberMessageSession(messageID, sessionID)
		c.messageSessionMu.Lock()
		if c.messageSessions[messageID] == sessionID {
			if c.ownMessageSessions == nil {
				c.ownMessageSessions = make(map[int64]string)
			}
			c.ownMessageSessions[messageID] = sessionID
		}
		c.messageSessionMu.Unlock()
	}
}

func (c *wsConnection) ownMessageSessionMatches(messageID int64, sessionID string) bool {
	if c == nil || messageID == 0 || sessionID == "" {
		return false
	}
	c.messageSessionMu.Lock()
	defer c.messageSessionMu.Unlock()
	return c.messageSessions[messageID] == sessionID && c.ownMessageSessions[messageID] == sessionID
}

func (c *wsConnection) observeResolvedReply(event model.OneBotEvent, reply resolvedReplyContext) {
	if c == nil || c.mock || c.isClosed() || c.stealer == nil || reply.MessageID == "" || reply.SessionID != historyKey(event) {
		return
	}
	observeStickerSegments(
		c.stealer,
		c.generation,
		historyKey(event),
		reply.MessageID,
		reply.Segments,
		false,
	)
}

func (c *wsConnection) loadObservedSticker(
	ctx context.Context,
	event model.OneBotEvent,
	reply resolvedReplyContext,
	currentSegments []content.MessageSegment,
	messageID string,
	stickerIndex int,
) ([]byte, error) {
	currentMessageID := strconv.FormatInt(int64(event.MessageID), 10)
	if messageID == currentMessageID {
		return c.stickerDataFromSegments(ctx, currentSegments, stickerIndex)
	}
	if messageID == reply.MessageID && reply.SessionID == historyKey(event) && len(reply.Segments) > 0 {
		return c.stickerDataFromSegments(ctx, reply.Segments, stickerIndex)
	}

	numericID, ok := numericMessageID(messageID)
	if !ok {
		return nil, fmt.Errorf("OneBot message_id %q is not numeric", messageID)
	}
	resolved := c.lookupMessageContext(ctx, event, numericID)
	if len(resolved.Segments) == 0 {
		return nil, fmt.Errorf("OneBot get_msg returned no usable message segments for %s", messageID)
	}
	return c.stickerDataFromSegments(ctx, resolved.Segments, stickerIndex)
}

func (c *wsConnection) stickerDataFromSegments(ctx context.Context, segments []content.MessageSegment, stickerIndex int) ([]byte, error) {
	attachments := stickerAttachmentsFromSegments(segments)
	if stickerIndex < 0 || stickerIndex >= len(attachments) {
		return nil, fmt.Errorf("sticker index %d is unavailable", stickerIndex)
	}
	attachment := attachments[stickerIndex]
	if attachment.source != "" {
		return sticker.LoadImageSource(ctx, attachment.source)
	}
	if c == nil || c.stealer == nil || attachment.fileName == "" {
		return nil, fmt.Errorf("sticker index %d has no readable source", stickerIndex)
	}
	data, ok := c.stealer.ResolveLocalImage(attachment.fileName)
	if !ok {
		return nil, fmt.Errorf("sticker index %d is not in the local collection", stickerIndex)
	}
	return data, nil
}

// loadObservedImage resolves one trusted image attachment selected by message
// ID and image index. Current-message and already-resolved quote segments are
// used directly; anything else is fetched from the platform get_msg API, which
// revalidates that the message belongs to the current session.
func (c *wsConnection) loadObservedImage(
	ctx context.Context,
	event model.OneBotEvent,
	reply resolvedReplyContext,
	currentSegments []content.MessageSegment,
	messageID string,
	imageIndex int,
) ([]byte, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil, fmt.Errorf("OneBot message_id 不能为空")
	}
	if imageIndex < 0 {
		return nil, fmt.Errorf("image_index %d 不能小于 0", imageIndex)
	}
	if strings.HasPrefix(messageID, qqForwardImagePrefix) {
		return c.loadQQForwardImage(ctx, event, messageID, imageIndex)
	}

	currentMessageID := strconv.FormatInt(int64(event.MessageID), 10)
	if messageID == currentMessageID {
		return imageDataFromSegments(ctx, currentSegments, imageIndex)
	}
	quoteNodes := []resolvedReplyContext{reply}
	quoteNodes = append(quoteNodes, reply.Ancestors...)
	for _, quote := range quoteNodes {
		if quote.MessageID == messageID && quote.SessionID == historyKey(event) && len(quote.Segments) > 0 {
			return imageDataFromSegments(ctx, quote.Segments, imageIndex)
		}
	}

	numericID, ok := numericMessageID(messageID)
	if !ok {
		return nil, fmt.Errorf("OneBot message_id %q 不是数字", messageID)
	}
	resolved := c.lookupMessageContext(ctx, event, numericID)
	if len(resolved.Segments) == 0 {
		return nil, fmt.Errorf("OneBot get_msg 未能获取消息 %s 的可读内容", messageID)
	}
	return imageDataFromSegments(ctx, resolved.Segments, imageIndex)
}

// imageSourcesFromSegments returns one slot per image/mface segment, including
// segments whose source is unreadable. Keeping unreadable slots preserves the
// model-visible ordinal so image_index always refers to the same placeholder.
func imageSourcesFromSegments(segments []content.MessageSegment) []string {
	var sources []string
	for _, seg := range segments {
		if seg.Type != "image" && seg.Type != "mface" {
			continue
		}
		sources = append(sources, content.SegmentImageSource(seg))
	}
	return sources
}

func imageDataFromSegments(ctx context.Context, segments []content.MessageSegment, imageIndex int) ([]byte, error) {
	sources := imageSourcesFromSegments(segments)
	if imageIndex < 0 || imageIndex >= len(sources) {
		return nil, fmt.Errorf("image index %d is unavailable", imageIndex)
	}
	source := strings.TrimSpace(sources[imageIndex])
	if source == "" {
		return nil, fmt.Errorf("image index %d has no readable source", imageIndex)
	}
	return sticker.LoadImageSource(ctx, source)
}

func (r *resolvedReplyContext) addImageDescription(description string, scopes ...*runtimescope.Scope) {
	r.addPromptDescription("image_description", "图片描述", description, scopes...)
}

// addMediaDescription records an audio/video transcription of the quoted message.
func (r *resolvedReplyContext) addMediaDescription(description string, scopes ...*runtimescope.Scope) {
	r.addPromptDescription("media_description", "音视频转述", description, scopes...)
}

func (r *resolvedReplyContext) addPromptDescription(key, label, description string, scopes ...*runtimescope.Scope) {
	scope := runtimescope.First(scopes)
	description = strings.TrimSpace(description)
	if r == nil || r.Prompt == "" || description == "" {
		return
	}

	var context map[string]interface{}
	if err := json.Unmarshal([]byte(r.Prompt), &context); err != nil {
		scope.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("解析引用上下文失败: %v", err))
		return
	}
	context[key] = description

	prompt, err := json.Marshal(context)
	if err != nil {
		scope.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("更新引用%s失败: %v", label, err))
		return
	}
	r.Prompt = string(prompt)
}

func replyMessageID(event model.OneBotEvent) (int64, bool) {
	for _, raw := range EventRawMessages(event) {
		if messageID := replyMessageIDFromRaw(raw); messageID != 0 {
			return messageID, true
		}
	}
	return 0, false
}

func replyMessageIDFromRaw(raw json.RawMessage) int64 {
	var entries []struct {
		Type string
		Data map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &entries) == nil {
		for _, entry := range entries {
			if entry.Type != "reply" {
				continue
			}
			var value json.Number
			if json.Unmarshal(entry.Data["id"], &value) == nil {
				if id, err := value.Int64(); err == nil {
					return id
				}
			}
			var text string
			if json.Unmarshal(entry.Data["id"], &text) == nil {
				if id, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
					return id
				}
			}
		}
		return 0
	}
	for _, segment := range ParseMessageSegments(raw) {
		if segment.Type != "reply" {
			continue
		}
		if messageID, ok := numericMessageID(segment.Data["id"]); ok {
			return messageID
		}
	}
	return 0
}

func numericMessageID(value interface{}) (int64, bool) {
	switch typed := value.(type) {
	case string:
		messageID, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return messageID, err == nil
	case float64:
		messageID := int64(typed)
		return messageID, float64(messageID) == typed
	case json.Number:
		messageID, err := typed.Int64()
		return messageID, err == nil
	case int64:
		return typed, true
	case int:
		return int64(typed), true
	default:
		return 0, false
	}
}

func (c *wsConnection) logReplyLookupFailure(messageID int64, detail string) {
	// Keep failures non-fatal: the current message can still wake the bot via
	// an explicit at/name signal even when historical content is unavailable.
	c.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("引用消息查询失败 message=%d: %s", messageID, detail))
}
