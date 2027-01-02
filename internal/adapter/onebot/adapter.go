package onebot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/botloop"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/directchat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/heartbeat"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/silentignore"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsauth"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Adapter 实现 core.MessageAdapter 接口，管理 OneBot WebSocket 连接与消息收发。
type Adapter struct {
	fileHTTPClient     *http.Client
	scope              *runtimescope.Scope
	engine             *llm.Engine
	stealer            *sticker.Stealer
	mu                 sync.RWMutex
	conns              map[*wsConnection]struct{}
	incomingDispatcher core.IncomingDispatcher
	llmErrorReplies    llmErrorReplyLimiter
	connectionConfig   wsclient.Config
	clientCancel       context.CancelFunc
	clientRunning      bool
	stopped            bool
}

// NewAdapter 创建一个新的 OneBot 适配器实例。
func NewAdapter(engine *llm.Engine) *Adapter {
	var scope *runtimescope.Scope
	if engine != nil {
		scope = engine.Scope
	}
	a := NewDeliveryAdapter(scope)
	a.engine = engine
	return a
}

// NewDeliveryAdapter owns the instance's connections and action responses.
// Inbound events require a separate, trusted dialogue consumer.
func NewDeliveryAdapter(scope *runtimescope.Scope) *Adapter {
	return &Adapter{scope: scope, conns: make(map[*wsConnection]struct{})}
}

func (a *Adapter) SetStealer(s *sticker.Stealer) {
	a.stealer = s
}

// SetIncomingDispatcher configures dispatch before the adapter starts serving.
func (a *Adapter) SetIncomingDispatcher(dispatcher core.IncomingDispatcher) {
	a.incomingDispatcher = dispatcher
}

func (c *wsConnection) observeStickers(event model.OneBotEvent) {
	if c == nil || c.stealer == nil || event.PostType != "message" ||
		(event.MessageType != "group" && event.MessageType != "private") {
		return
	}
	messageID := strconv.FormatInt(int64(event.MessageID), 10)
	observeStickerSegments(
		c.stealer,
		c.generation,
		historyKey(event),
		messageID,
		ParseMessageSegments(event.Message),
		event.MessageType == "group",
	)
}

func (c *wsConnection) resolveLocalImageSegments(segments []content.MessageSegment) []content.MessageSegment {
	if c == nil || c.stealer == nil {
		return segments
	}
	resolved := segments
	copied := false
	for index, segment := range segments {
		if segment.Type != "image" && segment.Type != "mface" {
			continue
		}
		if content.SegmentImageSource(segment) != "" {
			continue
		}
		fileName, ok := segment.Data["file"].(string)
		if !ok {
			continue
		}
		data, found := c.stealer.ResolveLocalImage(fileName)
		if !found {
			continue
		}
		if !copied {
			resolved = append([]content.MessageSegment(nil), segments...)
			copied = true
		}
		resolved[index].Data = make(map[string]any)
		for key, value := range segment.Data {
			resolved[index].Data[key] = value
		}
		resolved[index].Data["base64"] = base64.StdEncoding.EncodeToString(data)
	}
	return resolved
}

func (a *Adapter) observeStickers(event model.OneBotEvent) {
	if a.stealer == nil || event.PostType != "message" ||
		(event.MessageType != "group" && event.MessageType != "private") {
		return
	}
	a.mu.RLock()
	var firstConn *wsConnection
	for c := range a.conns {
		firstConn = c
		break
	}
	a.mu.RUnlock()
	scope := ""
	if firstConn != nil {
		scope = firstConn.generation
	}
	messageID := strconv.FormatInt(int64(event.MessageID), 10)
	observeStickerSegments(
		a.stealer,
		scope,
		historyKey(event),
		messageID,
		ParseMessageSegments(event.Message),
		event.MessageType == "group",
	)
}

// ID 返回平台唯一标识 "onebot"
func (a *Adapter) ID() string {
	return "onebot"
}

func (a *Adapter) registerConn(c *wsConnection) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		_ = c.Close()
		return
	}
	a.conns[c] = struct{}{}
}

func (a *Adapter) unregisterConn(c *wsConnection) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.conns, c)
}

// ConnectionCount reports live OneBot WebSocket sessions. It is read-only.
func (a *Adapter) ConnectionCount() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.conns)
}

// Send 将 core.OutgoingMessage 转换为 OneBot Action 并发送到活跃连接。
// 注意：在当前 Stage 1 阶段，若存在多个活跃 OneBot 连接且未在 Metadata 中指定连接标识，
// Send 将向所有活跃连接发送以确保送达；未来多实例场景可通过 Metadata["self_id"] 等精细路由。
func (a *Adapter) Send(ctx context.Context, msg core.OutgoingMessage) error {
	a.mu.RLock()
	conns := make([]*wsConnection, 0, len(a.conns))
	for c := range a.conns {
		conns = append(conns, c)
	}
	a.mu.RUnlock()

	if len(conns) == 0 {
		return fmt.Errorf("onebot: 没有可用的活跃 WebSocket 连接")
	}

	actionName := "send_private_msg"
	idKey := "user_id"
	if msg.MessageType == "group" {
		actionName = "send_group_msg"
		idKey = "group_id"
	}

	// 构造消息段，支持文本与多媒体类型（image, record/audio, video）
	var segments []tools.OneBotSegment
	if msg.Content != "" {
		segments = append(segments, tools.OneBotSegment{
			Type: "text",
			Data: map[string]any{"text": msg.Content},
		})
	}
	for _, att := range msg.Attachments {
		if err := validateOutboundMediaURL(att.URL); err != nil {
			return fmt.Errorf("onebot: %w", err)
		}
		switch att.Type {
		case core.AttachmentTypeImage:
			data := map[string]any{"file": att.URL}
			if att.SubType == 1 {
				data["sub_type"] = 1
				data["subType"] = 1
			}
			segments = append(segments, tools.OneBotSegment{
				Type: "image",
				Data: data,
			})
		case core.AttachmentTypeAudio:
			segments = append(segments, tools.OneBotSegment{
				Type: "record",
				Data: map[string]any{"file": att.URL},
			})
		case core.AttachmentTypeVideo:
			segments = append(segments, tools.OneBotSegment{
				Type: "video",
				Data: map[string]any{"file": att.URL},
			})
		default:
			return fmt.Errorf("onebot: unsupported attachment type %q", att.Type)
		}
	}

	if len(segments) == 0 {
		return fmt.Errorf("onebot: cannot send empty message (no content and no valid attachments)")
	}

	// 将 TargetID 转为 int64 以符合 OneBot 规范（若非数字则保留原始字符串）
	var targetVal any = msg.TargetID
	if idInt, err := strconv.ParseInt(msg.TargetID, 10, 64); err == nil {
		targetVal = idInt
	}

	botAction := model.OneBotAction{
		Action: actionName,
		Params: map[string]any{
			idKey:     targetVal,
			"message": segments,
		},
		Echo: fmt.Sprintf("onebot_send_%s", msg.TargetID),
	}

	data, err := json.Marshal(botAction)
	if err != nil {
		return fmt.Errorf("onebot: 序列化 action 失败: %w", err)
	}

	var errs []error
	for _, c := range conns {
		if err := c.WriteMessage(websocket.TextMessage, data); err != nil {
			if a.engine != nil {
				a.engine.Log().Error(logs.WEBSOCKET, fmt.Sprintf("OneBot Adapter Send 失败: %v", err))
			}
			errs = append(errs, err)
		} else {
			c.recordHistoryAction(botAction, oneBotAPIResponse{}, "sent")
		}
	}
	return errors.Join(errs...)
}

// ToIncomingMessage 将 model.OneBotEvent 转换为统一的 core.IncomingMessage。
// 供后续统一消息处理管道使用。
func ToIncomingMessage(event model.OneBotEvent) core.IncomingMessage {
	var senderName, senderCard string
	if event.Sender != nil {
		senderName = event.Sender.Nickname
		senderCard = event.Sender.Card
	}

	var groupID string
	if event.GroupID != 0 {
		groupID = strconv.FormatInt(event.GroupID, 10)
	}

	return core.IncomingMessage{
		ID:          strconv.FormatInt(int64(event.MessageID), 10),
		SessionID:   historyKey(event),
		UserID:      strconv.FormatInt(event.UserID, 10),
		SenderName:  senderName,
		SenderCard:  senderCard,
		Content:     string(event.Message),
		Platform:    "onebot",
		AdapterID:   "onebot",
		MessageType: event.MessageType,
		GroupID:     groupID,
		CreatedAt:   time.Now(),
		Metadata:    map[string]any{"is_admin": event.IsAdmin},
		RawMessage:  event,
	}
}

func (a *Adapter) incomingSenderIsAdmin(event model.OneBotEvent, mock bool) bool {
	if mock || a.engine == nil || a.engine.Scope == nil || event.UserID <= 0 || event.PokeID != "" ||
		event.PostType != "message" || (event.MessageType != "group" && event.MessageType != "private") {
		return false
	}
	return isConfiguredQQAdmin(event.UserID, a.engine.Scope)
}

// Handler 返回用于注册到 HTTP mux 的 WebSocket Handler
func (a *Adapter) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mock := directchat.IsRequest(r)
		if !mock && !wsauth.Authorize(w, r, a.connectionConfig.InboundToken) {
			return
		}
		if a.connectionConfig.Disabled && !mock {
			http.Error(w, "当前适配器连接未启用", http.StatusServiceUnavailable)
			return
		}
		if a.connectionConfig.Mode == wsclient.Forward && !mock {
			http.Error(w, "当前适配器使用正向 WebSocket（FA 作为客户端）", http.StatusConflict)
			return
		}
		done, ok := a.scope.Enter()
		if !ok {
			http.Error(w, "实例未启用", http.StatusServiceUnavailable)
			return
		}
		defer done()
		localUpgrader := upgrader
		if mock {
			localUpgrader.Subprotocols = []string{directchat.Subprotocol}
		}
		if a.scope != nil {
			localUpgrader.CheckOrigin = a.scope.CheckOrigin
		}

		conn, err := localUpgrader.Upgrade(w, r, nil)
		if err != nil {
			a.scope.Log().Error(logs.WEBSOCKET, fmt.Sprintf("WebSocket 升级失败: %v", err))
			return
		}
		a.serveConnection(r.Context(), conn, mock, r.RemoteAddr)
	}
}

func (a *Adapter) serveConnection(ctx context.Context, conn *websocket.Conn, mock bool, peer string) {
	wsConn := newWSConnection(conn, a.scope)
	wsConn.engine = a.engine
	wsConn.stealer = a.stealer
	wsConn.fileHTTPClient = a.fileHTTPClient
	wsConn.llmErrorReplies = &a.llmErrorReplies
	wsConn.mock = mock
	stopCancellation := context.AfterFunc(ctx, func() { _ = wsConn.Close() })
	defer stopCancellation()
	a.registerConn(wsConn)
	if wsConn.Context().Err() != nil {
		wsConn.Close()
	}
	defer func() {
		a.unregisterConn(wsConn)
		wsConn.Close()
		wsConn.inFlight.Wait()
		if wsConn.stealer != nil {
			wsConn.stealer.ClearObservedScope(wsConn.generation)
		}
		if wsConn.mock && a.engine != nil {
			if a.engine.SessionManager != nil {
				wsConn.mockSessions.Range(func(key, _ any) bool {
					if sessionID, ok := key.(string); ok {
						a.engine.SessionManager.Delete(sessionID)
					}
					return true
				})
			}
			if a.engine.SandboxBackend != nil {
				wsConn.mockSessions.Range(func(key, _ any) bool {
					if sessionID, ok := key.(string); ok {
						if err := a.engine.SandboxBackend.Release(context.Background(), sessionID); err != nil && !errors.Is(err, sandbox.ErrSandboxDisabled) {
							a.engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("释放 mock sandbox session %s 失败: %v", sessionID, err))
						}
					}
					return true
				})
			}
		}
	}()

	a.scope.Log().Info(logs.WEBSOCKET, fmt.Sprintf("WebSocket 连接已建立: %s", peer))
	reader := heartbeat.Start(wsConn.Context(), conn, wsConn.Close)
	defer reader.Close()
	if a.engine == nil {
		// No trusted intake is installed. Process ACKs only, without invoking
		// commands, history, or external dispatch outside the ingress gate.
		a.readFrames(wsConn, reader, nil)
		return
	}

	// Keep the sole socket reader available for ACKs while synchronous intake
	// (including sticker policy) waits. One FIFO consumer per connection keeps
	// event order and applies backpressure without dropping events on overflow.
	inbound := make(chan model.OneBotEvent, 32)
	wsConn.inFlight.Go(func() {
		defer close(inbound)
		a.readFrames(wsConn, reader, inbound)
	})
	// Drain frames received before peer EOF, as the synchronous reader did.
	// Explicit connection or scope cancellation stops intake immediately.
	a.processInbound(wsConn, inbound)
}

func (a *Adapter) readFrames(wsConn *wsConnection, reader *heartbeat.Reader, inbound chan<- model.OneBotEvent) {
	for {
		_, message, err := reader.ReadMessage()
		if err != nil {
			if a.connectionConfig.Mode == wsclient.Forward && !wsConn.mock {
				a.scope.Log().Warn(logs.WEBSOCKET, "正向 WebSocket 连接已断开")
			} else {
				a.scope.Log().Error(logs.WEBSOCKET, fmt.Sprintf("读取消息失败: %v", err))
			}
			break
		}

		if wsConn.handleAPIResponse(message) || inbound == nil {
			continue
		}

		var event model.OneBotEvent
		if err := json.Unmarshal(message, &event); err != nil {
			a.scope.Log().Error(logs.WEBSOCKET, fmt.Sprintf("消息解析失败: %v", err))
			continue
		}

		if event.MetaEventType == "heartbeat" {
			continue
		}
		select {
		case inbound <- event:
		case <-wsConn.Context().Done():
			return
		}
	}
}

func (a *Adapter) processInbound(wsConn *wsConnection, inbound <-chan model.OneBotEvent) {
	for event := range inbound {
		if wsConn.Context().Err() != nil {
			return
		}
		if a.silentlyIgnored(wsConn, event) {
			continue
		}
		event.IsAdmin = a.incomingSenderIsAdmin(event, wsConn.mock)
		wsConn.rememberInboundFileNotice(event)
		previousError := wsConn.takePreviousError(event)
		// A temporary conversation never enters the chat archive.
		var tempChat *tempChatRequest
		if !wsConn.mock {
			tempChat, _ = parseTempChatCommand(event)
		}
		if tempChat == nil {
			event.HistoryID = wsConn.recordIncomingHistory(event)
		}

		if event.PostType == "notice" && !wsConn.mock && a.engine != nil && a.engine.GroupManager != nil {
			groupIDStr := strconv.FormatInt(event.GroupID, 10)
			userIDStr := strconv.FormatInt(event.UserID, 10)
			if groupIDStr != "" && userIDStr != "" {
				gStore, err := a.engine.GroupManager.GetGroupStore(groupIDStr)
				if err != nil {
					a.engine.ContinueAfterMemoryStorageError(err)
					continue
				}
				if gStore != nil {
					switch event.NoticeType {
					case "group_admin":
						if event.SubType == "set" {
							err = gStore.UpdateMemberRole(userIDStr, memory.GroupRoleAdmin)
						} else if event.SubType == "unset" {
							err = gStore.UpdateMemberRole(userIDStr, memory.GroupRoleMember)
						}
					}
					if err != nil {
						a.engine.ContinueAfterMemoryStorageError(err)
						continue
					}
				}
			}
		}

		if wsConn.mock && a.engine != nil && a.engine.SessionManager != nil {
			// Mark at intake, before reservation, bot-loop tracking or any LLM run,
			// so Direct Chat sessions are never observable as real sessions.
			a.engine.SessionManager.GetOrCreate(wsConn.historyKey(event)).MarkMock()
		}

		if event.PostType == "notice" && event.NoticeType == "notify" && event.SubType == "poke" {
			var accepted bool
			event, accepted = a.normalizePoke(event, wsConn.mock)
			if !accepted {
				continue
			}
		}

		if handleRuntimeStatusCommand(wsConn, event, a.engine) {
			continue
		}
		if handleMsgIDCommand(wsConn, event, a.engine) {
			continue
		}
		var tempChatOptions *llm.TempChat
		if tempChat != nil {
			if tempChat.empty {
				replyTempChatUsage(wsConn, event, a.engine)
				continue
			}
			// Reserved commands above saw the raw message. From here on only the
			// prompt remains, and it must not be mistaken for another command.
			event = tempChat.event
			tempChatOptions = &tempChat.options
		}

		var warningNotice string
		var botLoopSoft bool
		var botLoopObservation *llm.BotLoopObservation
		var botLoopConfig botloop.Config
		var botLoopUserID string
		var botLoopMarked bool
		var routing EventRouting
		if event.PostType == "message" &&
			(event.MessageType == "group" || event.MessageType == "private") {
			if !wsConn.mock {
				a.engine.RecordIncomingMessage()
			}
			if event.PokeID == "" {
				wsConn.rememberMessageSession(int64(event.MessageID), wsConn.historyKey(event))
			}
			var scope *runtimescope.Scope
			if a.engine != nil {
				scope = a.engine.Scope
			}
			routing = EventRouting{
				Derived:     true,
				WakeSignals: DetectGroupWakeSignals(event, scope),
			}
			if tempChat != nil && event.MessageType == "group" {
				// The command itself addresses the bot; never roll a proactive reply.
				routing.WakeSignals = GroupWakeSignals{AtBot: true}
			}
			if a.engine != nil && a.engine.SessionManager != nil {
				botLoopConfig = botloop.Parse(a.engine.Getenv, a.engine.Scope.BotLoopRevision())
				if botLoopConfig.Enabled() {
					botLoopUserID = strconv.FormatInt(event.UserID, 10)
					botLoopMarked = botLoopConfig.IsMarked("onebot", botLoopUserID)
					botLoopObservation = a.engine.SessionManager.GetOrCreate(wsConn.historyKey(event)).BeginBotLoop(
						botLoopUserID, botLoopMarked, botLoopConfig.Revision(), isExplicitlyWoken(event, a.engine, routing),
					)
				}
			}
			if !wsConn.mock && tempChat == nil && handleAdminCommand(wsConn, event, a.engine, previousError) {
				botLoopObservation.Finish(false, botLoopConfig.Limit())
				continue
			}
		}
		canDispatch := !wsConn.mock && tempChat == nil && a.incomingDispatcher != nil && a.incomingDispatcher.IsEnabled() && a.incomingDispatcher.IsConfigured() &&
			event.PostType == "message" && (event.MessageType == "group" || event.MessageType == "private")
		if a.engine != nil && a.engine.Security != nil && event.PostType == "message" &&
			(isWoken(event, a.engine, routing) || canDispatch || hasInboundFiles(event)) {
			secPlatform := "onebot"
			if wsConn.mock {
				secPlatform = "mock"
			}
			principal, principalErr := security.NewPrincipal(secPlatform, strconv.FormatInt(event.UserID, 10))
			if principalErr != nil {
				botLoopObservation.Finish(false, botLoopConfig.Limit())
				continue
			}
			var decision security.WatchdogDecision
			reviewText := extractUserText(ParseMessageSegments(event.Message))
			if wsConn.mock {
				decision = a.engine.Security.GateIngressDryRun(principal, reviewText, security.AuditEvent{Instance: a.engine.InstanceID, Session: wsConn.historyKey(event)})
			} else {
				decision = a.engine.Security.GateIngressWithContext(a.engine.Context(), principal, reviewText, security.AuditEvent{Instance: a.engine.InstanceID, Session: wsConn.historyKey(event)})
			}
			if security.Blocks(decision.Action) {
				directReply := shouldSendSecurityDirectReply(event, a.engine, routing)
				if directReply && isBannedRejection(a.engine.Security, principal, decision) {
					directReply = allowBannedRejectReply(event, routing.WakeSignals, &a.engine.BannedRejectGate, a.engine.Getenv,
						principal.Key()+":"+wsConn.historyKey(event), time.Now())
				}
				if directReply {
					if botLoopObservation.Finish(true, botLoopConfig.Limit()) && botLoopConfig.Hard() {
						continue
					}
				} else {
					botLoopObservation.Finish(false, botLoopConfig.Limit())
				}
				if decision.IsFailure {
					logs.Warn(logs.SYSTEM, fmt.Sprintf("OneBot 请求因安全审查服务异常被拒绝: user=%d eval_id=%s", event.UserID, decision.EvaluationID))
				} else {
					logs.Warn(logs.SYSTEM, fmt.Sprintf("OneBot 消息被安全控制拦截: user=%d action=%s reason=%s eval_id=%s", event.UserID, decision.Action, decision.Reason, decision.EvaluationID))
					if event.MessageType == "group" && decision.SanitizedContent != "" && tempChat == nil {
						captureGroupCompactText(event, decision.SanitizedContent, a.engine)
					}
				}
				if directReply {
					summary := a.engine.Security.RejectMessage(principal, decision)
					msg := security.ReportRejection(a.engine.Log(), summary, decision)
					action := "send_private_msg"
					type1 := "user_id"
					id := strconv.FormatInt(event.UserID, 10)
					if event.MessageType == "group" {
						action = "send_group_msg"
						type1 = "group_id"
						id = strconv.FormatInt(event.GroupID, 10)
					}
					sendDirectReplyFor(tempChatOrigin(tempChatOptions), action, type1, id, "echo_security_gate", event, wsConn, msg)
				}
				continue
			} else if decision.Action == security.WatchdogFilter && decision.SanitizedContent != "" {
				logs.Warn(logs.SYSTEM, fmt.Sprintf("OneBot 消息被安全控制脱敏: user=%d category=%s eval_id=%s", event.UserID, decision.Classification.Category, decision.EvaluationID))
				event.Message = SanitizeOneBotMessage(event.Message, decision.SanitizedContent)
				if len(event.Messages) > 0 && string(event.Messages) != "null" {
					var raws []json.RawMessage
					if err := json.Unmarshal(event.Messages, &raws); err == nil && len(raws) > 0 {
						var sanitizedRaws []json.RawMessage
						for _, raw := range raws {
							sanitizedRaws = append(sanitizedRaws, SanitizeOneBotMessage(raw, decision.SanitizedContent))
						}
						b, _ := json.Marshal(sanitizedRaws)
						event.Messages = b
					} else {
						event.Messages = nil
					}
				}
			} else if decision.Action == security.WatchdogWarn {
				warningNotice = decision.WarningNotice
			}
		}

		wsConn.rememberInboundFiles(event)

		routeCtx := wsConn.Context()
		routeScope := oneBotRouteScope(event)
		var routeSnapshot *modelservice.Snapshot
		if a.engine != nil && a.engine.Models != nil && event.PostType == "message" &&
			(event.MessageType == "group" || event.MessageType == "private") {
			routeSnapshot = a.engine.Models.Snapshot(routeCtx)
		}
		botLoopEligible := isWoken(event, a.engine, routing) && (routeSnapshot == nil ||
			(routeSnapshot.LoadError() == nil && !routeSnapshot.IsUnavailable(routeCtx, modelservice.WorkloadDialogue, routeScope)))
		var botLoopExceeded bool
		if event.PokeID != "" {
			var admitted bool
			botLoopExceeded, admitted = botLoopObservation.FinishWithAdmission(
				botLoopEligible, botLoopConfig.Limit(), func(exceeded bool) bool {
					return !botLoopEligible || (exceeded && botLoopConfig.Hard()) || a.admitPoke(event)
				},
			)
			if !botLoopEligible || !admitted || (botLoopExceeded && botLoopConfig.Hard()) {
				if routeSnapshot != nil && routeSnapshot.LoadError() != nil {
					a.engine.PauseOnStorageError(routeSnapshot.LoadError())
				}
				continue
			}
		} else {
			botLoopExceeded = botLoopObservation.Finish(botLoopEligible, botLoopConfig.Limit())
		}
		if botLoopExceeded && !botLoopConfig.Hard() {
			botLoopSoft = true
		}

		if canDispatch && !wsConn.isClosed() {
			incoming := ToIncomingMessage(event)
			var text strings.Builder
			for _, segment := range ParseMessageSegments(event.Message) {
				if segment.Type == "text" {
					if part, ok := segment.Data["text"].(string); ok {
						text.WriteString(part)
					}
				}
			}
			incoming.Content = text.String()
			if err := a.incomingDispatcher.DispatchIncoming(wsConn.Context(), incoming); err != nil {
				if a.engine != nil {
					a.engine.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("ActionsCat 入站分发失败: %v", err))
				}
			}
		}

		if botLoopExceeded && botLoopConfig.Hard() {
			continue
		}

		if routeSnapshot != nil {
			if err := routeSnapshot.LoadError(); err != nil {
				a.engine.PauseOnStorageError(err)
				continue
			}
			if routeSnapshot.IsUnavailable(routeCtx, modelservice.WorkloadDialogue, routeScope) {
				continue
			}
		}

		if wsConn.isClosed() {
			continue
		}
		var turn *llm.SessionTurn
		var sandboxUse llm.SandboxSessionUse
		if a.engine != nil && a.engine.SessionManager != nil && event.PostType == "message" &&
			(event.MessageType == "group" || event.MessageType == "private") && isWoken(event, a.engine, routing) {
			if !wsConn.mock {
				sandboxUse = a.engine.ReserveSandboxSession(wsConn.historyKey(event))
			}
			// Temporary conversations use their own invocation-local lane, never
			// the durable sender lane reserved for ordinary messages here.
			if tempChat == nil {
				lane := oneBotSenderLane(event.UserID)
				proactiveTurn := routing.WakeSignals.Proactive
				if proactiveTurn {
					lane = "proactive"
				}
				inject := proactiveTurn || (event.PokeID == "" && (event.MessageType == "private" || routing.WakeSignals.AtBot || routing.WakeSignals.Alias))
				turn = a.engine.SessionManager.GetOrCreate(wsConn.historyKey(event)).ReserveSequenceTurn(lane, inject, proactiveTurn)
			}
		}

		if event.PostType == "message" && event.MessageType == "group" && !wsConn.mock {
			// Member profiles and memory routes are memory: temporary runs leave them be.
			if a.engine != nil && a.engine.GroupManager != nil && tempChat == nil {
				groupIDStr := strconv.FormatInt(event.GroupID, 10)
				userIDStr := strconv.FormatInt(event.UserID, 10)
				if groupIDStr != "" && userIDStr != "" {
					gStore, err := a.engine.GroupManager.GetGroupStore(groupIDStr)
					if err == nil && gStore != nil {
						nickname := ""
						card := ""
						role := memory.GroupRoleUnknown
						if event.Sender != nil {
							nickname = event.Sender.Nickname
							card = event.Sender.Card
							role = memory.NormalizeGroupRole(event.Sender.Role)
						}
						_, err = gStore.ObserveMember(userIDStr, nickname, card, string(role), "onebot")
						if err == nil {
							gStore.RememberRoute(memory.GroupOwnerExplicit, core.RouteContext{Platform: "onebot", GroupID: groupIDStr})
							gStore.RememberRoute(groupIDStr, core.RouteContext{Platform: "onebot", GroupID: groupIDStr})
						}
					}
					if err != nil && !a.engine.ContinueAfterMemoryStorageError(err) {
						if turn != nil {
							turn.Done()
						}
						sandboxUse.Done()
						continue
					}
				}
			}
			if tempChat != nil {
				// Never buffered for group compaction.
			} else if isExplicitlyWoken(event, a.engine, routing) {
				guard := stageGroupCompactMessage(event, a.engine)
				if turn != nil {
					turn.AttachStagedGuard(guard)
				}
			} else {
				captureGroupCompactMessage(event, a.engine)
			}
		}

		if !wsConn.mock && tempChat == nil {
			if a.engine != nil && a.engine.Awareness != nil && event.PostType == "message" && (event.MessageType == "group" || event.MessageType == "private") {
				id := strconv.FormatInt(event.UserID, 10)
				if event.MessageType == "group" {
					id = strconv.FormatInt(event.GroupID, 10)
				}
				target := llm.AwarenessTargetFor("qq", event.MessageType, id)
				target.AdapterID = "onebot"
				a.engine.Awareness.Observe(target)
			}
			wsConn.observeStickers(event)
		}
		wsConn.inFlight.Add(1)
		if !a.engine.Go(func() {
			defer wsConn.inFlight.Done()
			defer sandboxUse.Done()
			if !sandboxUse.Wait(a.engine.Context()) {
				if turn != nil {
					turn.Done()
				}
				return
			}
			processEvent(wsConn, event, a.engine, turn, routeSnapshot, warningNotice, routing, botLoopSoft, tempChatOptions)
		}) {
			wsConn.inFlight.Done()
			if turn != nil {
				turn.Done()
			}
			sandboxUse.Done()
		}
	}
}

func stickerSourcesFromSegments(segments []content.MessageSegment) []string {
	var sources []string
	for _, seg := range segments {
		if seg.Type != "mface" &&
			(seg.Type != "image" || (!isStickerSubType(content.ImageSubType(seg.Data)) && !content.IsMarketFaceSegment(seg))) {
			continue
		}
		sources = append(sources, content.SegmentImageSource(seg))
	}
	return sources
}

type stickerAttachment struct {
	source   string
	fileName string
}

func stickerAttachmentsFromSegments(segments []content.MessageSegment) []stickerAttachment {
	attachments := make([]stickerAttachment, 0)
	for _, seg := range segments {
		if seg.Type != "mface" &&
			(seg.Type != "image" || (!isStickerSubType(content.ImageSubType(seg.Data)) && !content.IsMarketFaceSegment(seg))) {
			continue
		}
		attachment := stickerAttachment{source: content.SegmentImageSource(seg)}
		if attachment.source == "" {
			attachment.fileName, _ = seg.Data["file"].(string)
		}
		attachments = append(attachments, attachment)
	}
	return attachments
}

func observeStickerSegments(
	stealer *sticker.Stealer,
	scope string,
	sessionID string,
	messageID string,
	segments []content.MessageSegment,
	autoCollect bool,
) {
	for index, attachment := range stickerAttachmentsFromSegments(segments) {
		var loader sticker.ImageLoader
		if autoCollect {
			attachment := attachment
			loader = func(ctx context.Context) ([]byte, error) {
				if attachment.source != "" {
					return sticker.LoadImageSource(ctx, attachment.source)
				}
				if attachment.fileName == "" {
					return nil, fmt.Errorf("表情包没有可读取的数据")
				}
				data, ok := stealer.ResolveLocalImage(attachment.fileName)
				if !ok {
					return nil, fmt.Errorf("本地表情库中不存在 %s", attachment.fileName)
				}
				return data, nil
			}
		}
		stealer.ObserveScoped(
			sessionID,
			messageID,
			index,
			scope,
			loader,
			autoCollect,
		)
	}
}

func isStickerSubType(value any) bool {
	switch stickerType := value.(type) {
	case int:
		return stickerType == 1
	case int64:
		return stickerType == 1
	case float64:
		return stickerType == 1
	case string:
		return strings.TrimSpace(stickerType) == "1"
	case json.Number:
		return stickerType.String() == "1"
	default:
		return false
	}
}

func (a *Adapter) CloseConnections() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = true
	if a.clientCancel != nil {
		a.clientCancel()
	}
	for c := range a.conns {
		c.Close()
	}
}

func isWoken(event model.OneBotEvent, engine *llm.Engine, routings ...EventRouting) bool {
	if event.MessageType == "private" {
		return true
	}
	if event.MessageType != "group" {
		return false
	}
	if engine != nil && engine.Getenv("GROUP_REPLY_ON_MENTION") == "false" {
		return false
	}
	var wakeSignals GroupWakeSignals
	if len(routings) > 0 && routings[0].Derived {
		wakeSignals = routings[0].WakeSignals
	} else if engine != nil {
		wakeSignals = DetectGroupWakeSignals(event, engine.Scope)
	}
	return wakeSignals.Any()
}

func isExplicitlyWoken(event model.OneBotEvent, engine *llm.Engine, routings ...EventRouting) bool {
	if event.MessageType == "private" {
		return true
	}
	if event.MessageType != "group" {
		return false
	}
	if engine != nil && engine.Getenv("GROUP_REPLY_ON_MENTION") == "false" {
		return false
	}
	var wakeSignals GroupWakeSignals
	if len(routings) > 0 && routings[0].Derived {
		wakeSignals = routings[0].WakeSignals
	} else if engine != nil {
		wakeSignals = DetectGroupWakeSignals(event, engine.Scope)
	}
	return wakeSignals.Explicit()
}

func shouldSendSecurityDirectReply(event model.OneBotEvent, engine *llm.Engine, routings ...EventRouting) bool {
	return isExplicitlyWoken(event, engine, routings...)
}

func validateOutboundMediaURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("attachment requires a valid 'url': local 'path' without url is unsupported")
	}

	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "file/") {
		return fmt.Errorf("insecure media url %q: file:// scheme is forbidden", rawURL)
	}
	if len(rawURL) >= 2 && rawURL[1] == ':' && ((rawURL[0] >= 'a' && rawURL[0] <= 'z') || (rawURL[0] >= 'A' && rawURL[0] <= 'Z')) {
		return fmt.Errorf("insecure media url %q: local drive path is forbidden", rawURL)
	}
	if strings.HasPrefix(rawURL, `\\`) || strings.HasPrefix(rawURL, "//") {
		return fmt.Errorf("insecure media url %q: UNC or network path without scheme is forbidden", rawURL)
	}
	if strings.HasPrefix(rawURL, "/") || strings.HasPrefix(rawURL, ".") {
		return fmt.Errorf("insecure media url %q: local path without scheme is forbidden", rawURL)
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid media url %q: %w", rawURL, err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https":
		if parsed.Host == "" {
			return fmt.Errorf("insecure media url %q: missing host", rawURL)
		}
		return nil
	case "base64":
		return nil
	default:
		return fmt.Errorf("unsupported media url scheme %q: only http, https, and base64 are allowed", scheme)
	}
}

// silentlyIgnored drops messages, pokes and file-upload notices from users in SILENT_IGNORE_USER_IDS
// before any reply, history, memory or security processing. Direct Chat
// (mock) connections are never filtered.
func (a *Adapter) silentlyIgnored(conn *wsConnection, event model.OneBotEvent) bool {
	if a.engine == nil || conn.mock || event.UserID == 0 {
		return false
	}
	if !silentIgnoreEvent(event) {
		return false
	}
	return silentignore.Parse(a.engine.Getenv).Ignored("onebot", strconv.FormatInt(event.UserID, 10))
}

// silentIgnoreEvent reports whether the event is user-originated content that
// the ignore list covers: messages, pokes and file-upload notices (the latter
// would otherwise populate the per-connection inbound file cache).
func silentIgnoreEvent(event model.OneBotEvent) bool {
	switch event.PostType {
	case "message":
		return true
	case "notice":
		switch event.NoticeType {
		case "group_upload", "offline_file":
			return true
		case "notify":
			return event.SubType == "poke"
		}
	}
	return false
}

// RealConnectionCount excludes browser Direct Chat from platform diagnostics.
func (a *Adapter) RealConnectionCount() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	count := 0
	for conn := range a.conns {
		if !conn.mock && !conn.closed.Load() {
			count++
		}
	}
	return count
}
