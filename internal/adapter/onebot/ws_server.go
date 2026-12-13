package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/botloop"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/replyformat"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/internal/security"

	"github.com/gorilla/websocket"
)

// upgrader restricts browser WebSocket origins. Configure extra trusted origins
// with WS_ALLOWED_ORIGINS as a comma-separated list, for example:
// https://bot.example.com,https://admin.example.com
var upgrader = websocket.Upgrader{
	CheckOrigin: checkWebSocketOrigin,
}

var allowedOrigins []string

const maxTrustedMessageSessions = 4096

func init() {
	env := os.Getenv("WS_ALLOWED_ORIGINS")
	if env != "" {
		for _, o := range strings.Split(env, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				allowedOrigins = append(allowedOrigins, trimmed)
			}
		}
	}
}

func checkWebSocketOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Non-browser OneBot implementations often omit Origin; keep them working.
		return true
	}

	originURL, err := url.Parse(origin)
	if err != nil || originURL.Host == "" {
		logs.Error(logs.WEBSOCKET, fmt.Sprintf("拒绝 WebSocket 连接：非法 Origin %q", origin))
		return false
	}

	if strings.EqualFold(originURL.Host, r.Host) {
		return true
	}

	for _, allowed := range allowedOrigins {
		if strings.EqualFold(allowed, origin) || strings.EqualFold(allowed, originURL.Host) {
			return true
		}
	}

	logs.Error(logs.WEBSOCKET, fmt.Sprintf("拒绝 WebSocket 连接：Origin %q 不在允许列表", origin))
	return false
}

var nextConnGeneration uint64

// wsConnection is a thread-safe wrapper around a websocket.Conn
type wsConnection struct {
	*runtimescope.Scope
	engine              *llm.Engine
	llmErrorReplies     *llmErrorReplyLimiter
	conn                *websocket.Conn
	generation          string
	stealer             *sticker.Stealer
	mock                bool
	mockSessions        sync.Map
	inFlight            sync.WaitGroup
	completionMu        sync.Mutex // serializes detached worker admission with connection close
	closed              atomic.Bool
	ctx                 context.Context
	cancel              context.CancelFunc
	writeMu             sync.Mutex
	previousErrorMu     sync.Mutex
	previousErrors      map[string]*previousErrorReply // Protected by previousErrorMu; no message text is retained.
	outgoingErrorEchoes map[outgoingErrorEcho]struct{} // Protected by previousErrorMu; independent of lookup candidates.
	errorEchoOrder      []outgoingErrorEcho
	nextErrorEcho       int
	messageMu           sync.Mutex
	pendingMessage      map[string]chan oneBotAPIResponse
	nextMessageEcho     uint64
	messageSessionMu    sync.Mutex
	messageSessions     map[int64]string
	ownMessageSessions  map[int64]string
	messageSessionOrder []int64
	groupMu             sync.Mutex
	groupCache          map[int64]cachedGroupInfo
	pendingGroupByEcho  map[string]pendingGroupInfo
	pendingGroupByID    map[int64]string
	nextGroupEcho       uint64
	inboundFileMu       sync.Mutex
	inboundFiles        []*inboundFile
	fileHTTPClient      *http.Client
}

func newWSConnection(conn *websocket.Conn, scopes ...*runtimescope.Scope) *wsConnection {
	gen := fmt.Sprintf("onebot-conn-%d", atomic.AddUint64(&nextConnGeneration, 1))
	parentCtx := context.Background()
	var scope *runtimescope.Scope
	if len(scopes) > 0 && scopes[0] != nil {
		scope = scopes[0]
		if scope.Context() != nil {
			parentCtx = scope.Context()
		}
	}
	ctx, cancel := context.WithCancel(parentCtx)
	return &wsConnection{
		Scope:              scope,
		conn:               conn,
		generation:         gen,
		ctx:                ctx,
		cancel:             cancel,
		pendingMessage:     make(map[string]chan oneBotAPIResponse),
		messageSessions:    make(map[int64]string),
		ownMessageSessions: make(map[int64]string),
		groupCache:         make(map[int64]cachedGroupInfo),
		pendingGroupByEcho: make(map[string]pendingGroupInfo),
		pendingGroupByID:   make(map[int64]string),
	}
}

func (c *wsConnection) isClosed() bool {
	if c == nil {
		return true
	}
	return c.closed.Load()
}

func (c *wsConnection) Context() context.Context {
	if c == nil || c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *wsConnection) WriteMessage(messageType int, data []byte) error {
	return c.writeTurnMessage(messageType, data, nil)
}

func (c *wsConnection) writeTurnMessage(messageType int, data []byte, turn *llm.SessionTurn) error {
	var action map[string]json.RawMessage
	var actionName string
	if messageType != websocket.TextMessage || c.mock || json.Unmarshal(data, &action) != nil ||
		json.Unmarshal(action["action"], &actionName) != nil || !isMessageSendAction(actionName) {
		_, _, err := c.writeTurnMessagePending(messageType, data, turn)
		return err
	}
	// Raw sends return after the socket write, including sends from the reader
	// itself. Track their ACK asynchronously so the reader can dispatch it.
	echo, responses := c.registerActionRequest(actionName, "")
	action["echo"], _ = json.Marshal(echo)
	data, err := json.Marshal(action)
	if err != nil {
		c.clearMessageRequest(echo, responses)
		return err
	}
	key, reply, err := c.writeTurnMessagePending(messageType, data, turn)
	if err != nil || reply == nil {
		c.clearMessageRequest(echo, responses)
		c.finishOutgoingError(key, reply, err)
		return err
	}
	timeout := actionACKTimeout(c.Scope)
	if !c.Scope.Go(func() {
		_, ackErr := c.waitActionACK(actionName, echo, responses, timeout, c.Scope.Context())
		c.finishOutgoingError(key, reply, ackErr)
		if ackErr != nil {
			c.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("确认直接消息送达失败: %v", ackErr))
		}
	}) {
		c.clearMessageRequest(echo, responses)
		c.finishOutgoingError(key, reply, context.Canceled)
	}
	return err
}

// Only completion turns carry a destination. Its permission can change between
// native multipart sends or while a fallback is waiting for the socket.
type subagentWriteDestinationKey struct{}

// writeRefusedError is a deterministic rejection found while holding the socket
// lock, before any bytes were written (e.g. hot revocation of a cross-session
// target re-checked after waiting for the socket). Callers map it to a failed
// action response instead of a write error: the message provably did not go out.
type writeRefusedError struct{ cause error }

func (e *writeRefusedError) Error() string { return e.cause.Error() }
func (e *writeRefusedError) Unwrap() error { return e.cause }

// writeTurnMessagePending leaves delivery completion to the caller, allowing
// ACK-backed actions to publish their platform result instead of the socket write.
// The optional recheck runs under the socket lock right before writing: policy
// can change while a writer waits for the socket.
func (c *wsConnection) writeTurnMessagePending(messageType int, data []byte, turn *llm.SessionTurn, recheck ...func() error) (key string, reply *previousErrorReply, err error) {
	destination, _ := turn.Context().Value(subagentWriteDestinationKey{}).(*subagentDestination)
	if destination == nil {
		c.writeMu.Lock()
	} else if !destination.admit(turn.Context(), &c.writeMu) {
		return "", nil, context.Canceled
	}
	defer c.writeMu.Unlock()
	if len(recheck) > 0 && recheck[0] != nil {
		if err := recheck[0](); err != nil {
			return "", nil, &writeRefusedError{cause: err}
		}
	}
	if c.conn == nil || c.isClosed() {
		return "", nil, fmt.Errorf("websocket connection is closed")
	}
	err = turn.WithAuthority(func() error {
		if destination != nil && !destination.active() {
			return context.Canceled
		}
		if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		defer c.conn.SetWriteDeadline(time.Time{})
		if messageType == websocket.TextMessage {
			key, reply = c.beginOutgoingError(data)
		}
		return c.conn.WriteMessage(messageType, data)
	})
	return key, reply, err
}

func (c *wsConnection) Close() error {
	if c == nil {
		return nil
	}
	c.completionMu.Lock()
	wasOpen := c.closed.CompareAndSwap(false, true)
	c.completionMu.Unlock()
	if wasOpen && c.cancel != nil {
		c.cancel()
	}
	if wasOpen && c.stealer != nil && c.generation != "" {
		// Invalidate loading handles now, not after a slow in-flight turn.
		c.stealer.ClearObservedScope(c.generation)
	}
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Deprecated: HandleWS 是遗留的 WebSocket 入口。请改用 NewAdapter(engine).Handler()。
func HandleWS(engine *llm.Engine) http.HandlerFunc {
	adapter := NewAdapter(engine)
	if engine != nil && engine.Dispatcher != nil {
		engine.Dispatcher.RegisterAdapter(adapter)
	}
	return adapter.Handler()
}

// processEvent holds its reserved session turn until routing and reply finish.
func processEvent(conn *wsConnection, event model.OneBotEvent, engine *llm.Engine, turn *llm.SessionTurn, routeSnapshot *modelrouter.Snapshot, args ...any) {
	if conn != nil && conn.mock && conn.isClosed() {
		return
	}
	if conn != nil && conn.engine == nil && engine != nil {
		conn.engine = engine
	}
	var startEpoch uint64
	if turn != nil {
		startEpoch = turn.Epoch()
		turn.Wait()
		defer turn.Done()
		if engine != nil && engine.SessionManager != nil {
			if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
				if sess, isSess := sessCore.(*llm.SessionContext); isSess {
					if !turn.IsValid(sess) {
						return
					}
				}
			}
		}
	} else if engine != nil && engine.SessionManager != nil {
		if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
			if sess, isSess := sessCore.(*llm.SessionContext); isSess {
				startEpoch = sess.Epoch()
			}
		}
	}
	if conn != nil && conn.mock && conn.isClosed() {
		return
	}
	if event.PostType != "message" || (event.PokeID != "" && engine.Getenv("ENABLE_POKE") != "true") {
		return
	}
	var notice string
	var routing EventRouting
	var botLoopSoft bool
	var tempChat *llm.TempChat
	for _, arg := range args {
		switch v := arg.(type) {
		case *llm.TempChat:
			tempChat = v
		case string:
			notice = v
		case bool:
			botLoopSoft = v
		case EventRouting:
			routing = v
		case *EventRouting:
			if v != nil {
				routing = *v
			}
		}
	}

	if event.MessageType == "group" {
		engine.Log().Info(
			logs.WEBSOCKET,
			fmt.Sprintf(
				"收到群 [%d] 用户 [%d/%s] 的消息: %s",
				event.GroupID,
				event.UserID,
				senderDisplayName(event),
				redactInlineMediaForLog(event.Message),
			),
		)
		// 群聊被真实 @ 或名称/别名提及时触发对话（总开关；未设置视为启用）。
		// 两种唤醒信号等价；无信号消息仍已在读取协程中进入 running compact。
		if engine.Getenv("GROUP_REPLY_ON_MENTION") == "false" {
			return
		}
		var wakeSignals GroupWakeSignals
		if routing.Derived {
			wakeSignals = routing.WakeSignals
		} else {
			wakeSignals = DetectGroupWakeSignals(event, engine.Scope)
		}
		if !wakeSignals.Any() {
			return
		}
		var replyContext resolvedReplyContext
		if !wakeSignals.Proactive || !wakeSignals.StickerOnly {
			replyContext = conn.lookupReplyContext(event)
		}
		conn.observeResolvedReply(event, replyContext)
		if engine != nil && engine.SessionManager != nil {
			if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
				if sess, isSess := sessCore.(*llm.SessionContext); isSess && sess.Epoch() != startEpoch {
					return
				}
			}
		}
		responseContext := buildResponseContext(event, wakeSignals, replyContext.MentionsBot, conn.tempChatQuoteGuidance(event, replyContext))
		reply("send_group_msg", "group_id", strconv.FormatInt(event.GroupID, 10), "echo_agent_req_001", event, engine, conn, replyContext, responseContext, routeSnapshot, startEpoch, turn, wakeSignals, botLoopSoft, tempChat, nil, notice)

	} else if event.MessageType == "private" {
		engine.Log().Info(
			logs.WEBSOCKET,
			fmt.Sprintf(
				"收到用户 [%d/%s] 的私聊消息: %s",
				event.UserID,
				senderDisplayName(event),
				redactInlineMediaForLog(event.Message),
			),
		)
		replyContext := conn.lookupReplyContext(event)
		conn.observeResolvedReply(event, replyContext)
		if engine != nil && engine.SessionManager != nil {
			if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
				if sess, isSess := sessCore.(*llm.SessionContext); isSess && sess.Epoch() != startEpoch {
					return
				}
			}
		}
		responseContext := buildResponseContext(event, GroupWakeSignals{}, false, conn.tempChatQuoteGuidance(event, replyContext))
		reply("send_private_msg", "user_id", strconv.FormatInt(event.UserID, 10), "echo_private_001", event, engine, conn, replyContext, responseContext, routeSnapshot, startEpoch, turn, GroupWakeSignals{}, botLoopSoft, tempChat, nil, notice)
	}
}

// failureNotice uses only a server-issued ticket, enumerated status and a
// local reason. The report and provider/billing error may contain private text.
func (w *subagentWake) failureNotice(err error) string {
	status := "已结束"
	switch w.report.Status {
	case llm.SubagentStatusOK:
		status = "已完成"
	case llm.SubagentStatusPartial:
		status = "部分完成"
	case llm.SubagentStatusFailed:
		status = "执行失败"
	}
	reason := "未能生成结果摘要"
	if errors.Is(err, billing.ErrInsufficientFunds) {
		reason = "余额不足，未能生成结果摘要"
	}
	return fmt.Sprintf("子任务 %s %s；%s。", w.ticket.TaskID, status, reason)
}

// reply records terminal silence without sending or batching memory.
func reply(action string, type1 string, id string, echo string, event model.OneBotEvent, engine *llm.Engine, conn *wsConnection, replyContext resolvedReplyContext, responseContext string, routeSnapshot *modelrouter.Snapshot, startEpoch uint64, turn *llm.SessionTurn, wakeSignals GroupWakeSignals, botLoopSoft bool, tempChat *llm.TempChat, wake *subagentWake, notice string) {
	// Routing settings may have changed since intake, so also protect replies
	// that did not have a reservation when the adapter read the event.
	if !conn.mock {
		use := engine.ReserveSandboxSession(conn.historyKey(event))
		defer use.Done()
		if !use.Wait(engine.Context()) {
			return
		}
	}
	var billingReported atomic.Bool
	origin := tempChatOrigin(tempChat)
	var tempParent *llm.SessionTurn
	defer func() {
		if tempParent != nil {
			tempParent.Done()
		}
	}()
	// Temporary and completion runs own their billing, never a sender-lane ledger.
	var independentBilling *llm.BillingRunState
	validDelivery := func() bool {
		return wake == nil || (wake.ctx.Err() == nil && wake.destination.allowed(turn.Context()))
	}
	sendAction := func(action model.OneBotAction, recheck ...func() error) (oneBotAPIResponse, error) {
		if !validDelivery() {
			return oneBotAPIResponse{}, context.Canceled
		}
		if wake != nil {
			return conn.sendActionAndWaitContext(action, actionACKTimeout(conn.Scope), turn, wake.ctx, recheck...)
		}
		return conn.sendActionAndWaitTurn(action, actionACKTimeout(conn.Scope), turn, recheck...)
	}
	// Error and notice replies of a temporary conversation stay out of the archive too.
	sendDirectReply := func(action, type1, id, echo string, event model.OneBotEvent, conn *wsConnection, text string, turns ...*llm.SessionTurn) {
		if validDelivery() {
			sendDirectReplyFor(origin, action, type1, id, echo, event, conn, text, turns...)
		}
	}
	defer func() {
		if engine == nil || conn == nil || billingReported.Load() || !validDelivery() || turn.Interrupted() {
			return
		}
		var receipt string
		if wake != nil {
			if wake.destination.allowed(turn.Context()) {
				receipt = engine.UnreportedBillingReceipt(wake.ctx, independentBilling)
			}
		} else if tempChat != nil {
			receipt = engine.UnreportedBillingReceipt(engine.Context(), independentBilling)
		} else {
			receipt = turn.UnreportedReceipt(engine)
		}
		if receipt != "" {
			receiptAction := model.OneBotAction{Action: action, Params: map[string]any{type1: id, "message": receipt}, Echo: echo, TempChat: origin}
			response, err := sendAction(receiptAction)
			if err == nil && origin != nil {
				// Temporary messages are all marked, so a quote of this one is recognised.
				conn.recordBotMessageRef(conn.historyKey(event), receiptAction, response, false)
			}
		}
	}()
	if conn != nil && conn.mock && conn.isClosed() {
		return
	}
	routeScope := oneBotRouteScope(event)
	if routeSnapshot == nil && engine != nil && engine.ModelRouter != nil {
		routeSnapshot = engine.ModelRouter.Snapshot()
	}
	securityPlatform := "onebot"
	if conn.mock {
		securityPlatform = "mock"
	}
	evalCtx := engine.Security.EvaluateContext
	if conn.mock {
		evalCtx = engine.Security.EvaluateContextDryRun
	}
	routeCtx := runtimescope.WithContext(engine.Context(), engine.Scope)
	if engine != nil && engine.ModelRouter != nil {
		routeCtx = engine.ModelRouter.WithSnapshot(routeCtx, routeSnapshot)
	}
	// 1. Extract user's visible message
	segments := ParseMessageSegments(event.Message)
	if segments == nil {
		segments = []content.MessageSegment{}
	}
	segments = conn.resolveLocalImageSegments(segments)

	userText := extractUserText(segments)
	memoryText := userText
	var memoryImageDescription string
	var memoryMessageID string
	if event.MessageID != 0 {
		memoryMessageID = strconv.FormatInt(int64(event.MessageID), 10)
	}
	currentHasImage := content.IsContainImage(segments)
	quoteNodes := []*resolvedReplyContext{&replyContext}
	for i := range replyContext.Ancestors {
		quoteNodes = append(quoteNodes, &replyContext.Ancestors[i])
	}
	replyHasImage := false
	for _, quote := range quoteNodes {
		if content.IsContainImage(quote.Segments) {
			replyHasImage = true
			break
		}
	}
	forceStickerSilence := wakeSignals.Proactive && wakeSignals.StickerOnly
	currentHasMedia := content.ContainsMedia(segments)
	replyHasMedia := false
	for _, quote := range quoteNodes {
		if content.ContainsMedia(quote.Segments) {
			replyHasMedia = true
			break
		}
	}
	var visionMode, mediaMode modelrouter.BindingMode
	var visionTarget, mediaTarget modelrouter.Target
	var visionGuidance, mediaGuidance string
	if (currentHasImage || replyHasImage) && !forceStickerSilence {
		visionMode, visionTarget, visionGuidance = attachmentRoute(engine, routeSnapshot, routeScope, modelrouter.WorkloadVision,
			engine.VisionProvider, parity.NoVisionGuidance, parity.VisionRouteUnavailableGuidance)
		if visionMode == modelrouter.BindingFollowDialogue && !visionTarget.HasCapability("vision") {
			reportAttachmentRouteFailure(engine, modelrouter.WorkloadVision, fmt.Errorf("dialogue model %q lacks vision capability", visionTarget.ModelID))
			visionMode, visionGuidance = modelrouter.BindingDisabled, parity.VisionRouteUnavailableGuidance
		}
	}
	if (currentHasMedia || replyHasMedia) && !forceStickerSilence {
		mediaMode, mediaTarget, mediaGuidance = attachmentRoute(engine, routeSnapshot, routeScope, modelrouter.WorkloadMedia,
			engine.MediaProvider, parity.NoMediaGuidance, parity.MediaRouteUnavailableGuidance)
	}
	visionEnabled := visionMode == modelrouter.BindingModel
	mediaEnabled := mediaMode == modelrouter.BindingModel
	mediaBudget := newInboundMediaBudget()

	if engine != nil && engine.SessionManager != nil {
		if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
			if sess, isSess := sessCore.(*llm.SessionContext); isSess && sess.Epoch() != startEpoch {
				return
			}
		}
	}

	// Check balance before downloading or transcribing current or quoted attachments.
	if (visionEnabled || mediaEnabled || visionMode == modelrouter.BindingFollowDialogue || mediaMode == modelrouter.BindingFollowDialogue) && engine.BillingClient != nil && engine.BillingConfig.Enabled && !conn.mock && !wakeSignals.Proactive {
		bCtx, bCancel := context.WithTimeout(runtimescope.WithContext(engine.Context(), engine.Scope), engine.BillingConfig.Timeout)
		bal, err := engine.BillingClient.Balance(bCtx, "qq", strconv.FormatInt(event.UserID, 10))
		bCancel()
		if err != nil {
			if errors.Is(err, billing.ErrInsufficientFunds) {
				engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%d] 雪花余额不足，拒绝视觉处理", event.UserID))
				sendDirectReply(action, type1, id, echo, event, conn, engine.Log().ReportError(logs.SYSTEM, billing.FormatInsufficientFundsMessage(0), billing.ErrInsufficientFunds), turn)
				return
			}
			sendDirectReply(action, type1, id, echo, event, conn, engine.Log().ReportError(logs.SYSTEM, billing.FormatBillingUnavailableMessage(), fmt.Errorf("Alcyone 计费服务不可用 (fail-closed, vision): %w", err)), turn)
			return
		}
		if bal != nil && bal.Exists && bal.BalanceMinor <= 0 {
			engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%d] 雪花余额不足 (%d minor)，拒绝视觉处理", event.UserID, bal.BalanceMinor))
			sendDirectReply(action, type1, id, echo, event, conn, engine.Log().ReportError(logs.SYSTEM, billing.FormatInsufficientFundsMessage(bal.BalanceMinor), billing.ErrInsufficientFunds), turn)
			return
		}
	}

	// Backend silence keeps the original marker for history and memory buffering.
	var attachmentGuidance []string
	if currentHasImage && visionEnabled {
		imageDesc, imageDescribed := content.ProcessImageDescribed(routeCtx, segments, engine.VisionProvider, core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID})
		if !imageDescribed {
			imageDesc = ""
			attachmentGuidance = append(attachmentGuidance, "当前消息的图片没有可用的转述。")
		}
		if imageDesc != "" {
			if engine != nil && engine.Security != nil {
				principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
				if pErr == nil {
					decision := evalCtx(principal, security.SourceVisionResult, imageDesc, security.AuditEvent{
						Instance: engine.InstanceID,
						Session:  conn.historyKey(event),
					})
					if decision.IsFailure {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%d] 当前图片描述因安全审查服务异常被隔离剔除: %s", event.UserID, decision.SafeSummary))
						imageDesc = ""
					} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%d] 当前图片描述包含风险内容，已被脱敏替换: category=%s eval_id=%s", event.UserID, decision.Classification.Category, decision.EvaluationID))
						imageDesc = decision.SanitizedContent
					} else if decision.Action == security.WatchdogWarn && notice == "" {
						notice = decision.WarningNotice
					}
				}
			}
		}
		if imageDesc != "" {
			memoryImageDescription = imageDesc
			// The archive row was written before vision ran; annotate that row
			// with the vetted transcription. A degraded caption is not one.
			if tempChat == nil {
				conn.attachHistoryImageDescription(event.HistoryID, event, imageDesc)
			}
			if turn != nil {
				turn.StagedGuard().SetImageDescription(imageDesc)
			}
			userText = userText + " " + llm.VisionResultLabel + imageDesc
		}
	}
	if visionEnabled {
		for _, quote := range quoteNodes {
			if !content.IsContainImage(quote.Segments) {
				continue
			}
			imageDesc, imageDescribed := content.ProcessImageDescribed(routeCtx, quote.Segments, engine.VisionProvider, core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID})
			if !imageDescribed {
				attachmentGuidance = append(attachmentGuidance, fmt.Sprintf("引用消息 %s 的图片没有可用的转述。", quote.MessageID))
				continue
			}
			if imageDesc != "" {
				if engine != nil && engine.Security != nil {
					principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
					if pErr == nil {
						decision := evalCtx(principal, security.SourceVisionResult, imageDesc, security.AuditEvent{
							Instance: engine.InstanceID,
							Session:  conn.historyKey(event),
						})
						if decision.IsFailure {
							engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("引用消息图片描述因安全审查服务异常被隔离剔除: %s", decision.SafeSummary))
							imageDesc = ""
						} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
							engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("引用消息图片描述包含风险内容，已被脱敏替换: category=%s eval_id=%s", decision.Classification.Category, decision.EvaluationID))
							imageDesc = decision.SanitizedContent
						} else if decision.Action == security.WatchdogWarn && notice == "" {
							notice = decision.WarningNotice
						}
					}
				}
			}
			if imageDesc != "" {
				quote.addImageDescription(imageDesc, engine.Scope)
				// Credit the originally archived image, only inside this session and only
				// when this very event was admitted by the collection policy at inbound time.
				if tempChat == nil && quote.SessionID == conn.historyKey(event) {
					conn.attachQuotedHistoryImageDescription(event, quote.MessageID, imageDesc)
				}
			}
		}
	}

	var memoryMediaDescription string
	mediaRoute := core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID}
	vetMediaDescription := func(description, subject string) string {
		if description == "" || engine == nil || engine.Security == nil {
			return description
		}
		principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
		if pErr != nil {
			return description
		}
		decision := evalCtx(principal, security.SourceMediaResult, description, security.AuditEvent{
			Instance: engine.InstanceID,
			Session:  conn.historyKey(event),
		})
		switch {
		case decision.IsFailure:
			engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s音视频转述因安全审查服务异常被隔离剔除: %s", subject, decision.SafeSummary))
			return ""
		case decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock:
			engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s音视频转述包含风险内容，已被脱敏替换: category=%s eval_id=%s", subject, decision.Classification.Category, decision.EvaluationID))
			return decision.SanitizedContent
		case decision.Action == security.WatchdogWarn && notice == "":
			notice = decision.WarningNotice
		}
		return description
	}
	transcribeMedia := func(mediaSegments []content.MessageSegment, subject string) (string, int) {
		parts, failed := conn.loadInboundMedia(routeCtx, event, mediaSegments, mediaBudget)
		if len(parts) == 0 {
			return "", failed
		}
		description := vetMediaDescription(llm.CallMediaModel(routeCtx, engine.MediaProvider, mediaRoute, content.SegmentsText(mediaSegments), parts), subject)
		if description == "" {
			failed += len(parts)
		}
		return description, failed
	}
	if currentHasMedia && mediaEnabled {
		description, failed := transcribeMedia(segments, fmt.Sprintf("用户 [%d] 当前", event.UserID))
		if description != "" {
			memoryMediaDescription = description
			if turn != nil {
				turn.StagedGuard().SetMediaDescription(description)
			}
			userText = userText + " " + llm.MediaResultLabel + description
		}
		if failed > 0 {
			mediaGuidance = parity.MediaUnavailableGuidance
		}
	}
	if mediaEnabled {
		for _, quote := range quoteNodes {
			if !content.ContainsMedia(quote.Segments) {
				continue
			}
			description, failed := transcribeMedia(quote.Segments, "引用消息")
			if description != "" {
				quote.addMediaDescription(description, engine.Scope)
			}
			if failed > 0 && mediaGuidance == "" {
				mediaGuidance = parity.MediaUnavailableGuidance
			}
		}
	}

	if engine != nil && engine.SessionManager != nil {
		if sessCore, ok := engine.SessionManager.Get(conn.historyKey(event)); ok {
			if sess, isSess := sessCore.(*llm.SessionContext); isSess && sess.Epoch() != startEpoch {
				return
			}
		}
	}

	// 检查单条用户消息输入上限保护
	if len([]rune(userText)) > 30000 {
		engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("用户 [%d] 消息过长 (%d 字)，拒绝处理", event.UserID, len([]rune(userText))))
		if wakeSignals.Proactive {
			return
		}
		sendDirectReply(action, type1, id, echo, event, conn, engine.Log().ReportError(logs.SYSTEM, "消息处理失败：单条消息长度过长，超出处理限制", nil, conn.historyKey(event)), turn)
		return
	}

	var vettedReply string
	var fileQuotes []*resolvedReplyContext
	if replyContext.Prompt != "" {
		vettedReply = replyContext.promptWithAncestors()
		originalReply := vettedReply
		if engine != nil && engine.Security != nil {
			principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
			if pErr == nil {
				decision := evalCtx(principal, security.SourceUserQuote, vettedReply, security.AuditEvent{
					Instance: engine.InstanceID,
					Session:  conn.historyKey(event),
				})
				if decision.IsFailure {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("引用消息 (reply_context) 因安全审查服务异常被隔离剔除: %s", decision.SafeSummary))
					vettedReply = ""
				} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("引用消息 (reply_context) 包含风险内容，已被脱敏替换: category=%s eval_id=%s", decision.Classification.Category, decision.EvaluationID))
					vettedReply = decision.SanitizedContent
				} else if decision.Action == security.WatchdogWarn && notice == "" {
					notice = decision.WarningNotice
				}
			}
		}
		if vettedReply != "" && vettedReply == originalReply {
			fileQuotes = quoteNodes
		}
	}
	// Only attach native parts from quotes that passed the quote text review unchanged.
	var nativeParts []core.ContentPart
	if visionMode == modelrouter.BindingFollowDialogue || mediaMode == modelrouter.BindingFollowDialogue {
		supportsInlineMedia := api.Format(mediaTarget.APIFormat).SupportsInlineMedia()
		loadNativeAttachments := func(attachments []content.MessageSegment, subject string) {
			attachmentIndex := 0
			for _, seg := range attachments {
				kind := content.SegmentMediaKind(seg)
				isImage := content.IsImageSegment(seg)
				if !isImage && kind == content.MediaNone && seg.Type != "file" {
					continue
				}
				attachmentIndex++
				var part core.ContentPart
				var err error
				var label string
				switch {
				case isImage && visionMode == modelrouter.BindingFollowDialogue:
					label = "图片"
					part, err = content.ImageContentPart(routeCtx, seg)
					if err != nil {
						engine.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("读取%s的第 %d 个附件（图片）失败: %v", subject, attachmentIndex, err))
					}
				case kind != content.MediaNone && mediaMode == modelrouter.BindingFollowDialogue:
					label = mediaKindLabel(kind)
					if !supportsInlineMedia || !mediaTarget.HasCapability(string(kind)) {
						reportAttachmentRouteFailure(engine, modelrouter.WorkloadMedia, fmt.Errorf("dialogue model %q or API format %q does not support %s", mediaTarget.ModelID, mediaTarget.APIFormat, kind))
						attachmentGuidance = append(attachmentGuidance, fmt.Sprintf("主对话模型或接口不支持%s的第 %d 个附件（%s）。", subject, attachmentIndex, label))
						continue
					}
					part, err = conn.loadInboundMediaPart(routeCtx, event, seg, mediaBudget, kind)
				default:
					continue
				}
				if err != nil {
					attachmentGuidance = append(attachmentGuidance, fmt.Sprintf("%s的第 %d 个附件（%s）未能读取。", subject, attachmentIndex, label))
					continue
				}
				nativeParts = append(nativeParts, part)
			}
		}
		loadNativeAttachments(segments, "当前消息")
		for _, quote := range fileQuotes {
			loadNativeAttachments(quote.Segments, "引用消息（"+quote.MessageID+"）")
		}
	}

	// 2. Build the implicit context as a JSON string, replicating the OneBotEvent structure
	replyToBotMentionOnly := false
	contextMap := map[string]interface{}{
		"self_id":    event.SelfID,
		"post_type":  event.PostType,
		"user_id":    event.UserID,
		"message_id": event.MessageID,
	}
	if event.MetaEventType != "" {
		contextMap["meta_event_type"] = event.MetaEventType
	}
	if visionGuidance != "" {
		contextMap["interaction_guidance"] = visionGuidance
	}
	if mediaGuidance != "" {
		contextMap["media_guidance"] = mediaGuidance
	}
	if event.MessageType != "" {
		contextMap["message_type"] = event.MessageType
	}
	var groupName string
	if event.GroupID != 0 {
		contextMap["group_id"] = event.GroupID
		if conn != nil {
			groupName = conn.groupName(event.GroupID)
		}
		if groupName != "" {
			if engine != nil && engine.Security != nil {
				principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
				if pErr == nil {
					decision := evalCtx(principal, security.SourcePlatformMeta, groupName, security.AuditEvent{
						Instance: engine.InstanceID,
						Session:  conn.historyKey(event),
					})
					if decision.IsFailure {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群名称 [%s] 因安全审查服务异常被隔离剔除: %s", groupName, decision.SafeSummary))
						groupName = ""
					} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群名称 [%s] 包含风险内容，已被脱敏替换: category=%s eval_id=%s", groupName, decision.Classification.Category, decision.EvaluationID))
						groupName = decision.SanitizedContent
					}
				}
			}
			if groupName != "" {
				contextMap["group_name"] = groupName
			}
		}
		toolSegs := make([]tools.OneBotSegment, len(segments))
		for i, s := range segments {
			toolSegs[i] = tools.OneBotSegment{Type: s.Type, Data: s.Data}
		}
		hasReply := replyContext.Prompt != "" || replyContext.MessageID != ""
		if !hasReply {
			for _, s := range segments {
				if s.Type == "reply" {
					hasReply = true
					break
				}
			}
		}
		var mentionOnly bool
		if len(toolSegs) > 0 {
			mentionOnly = parity.IsMentionOnlyOneBotSegments(event.MessageType == "group", event.SelfID, toolSegs, currentHasImage || replyHasImage || currentHasMedia || replyHasMedia || replyContext.Prompt != "", hasReply)
		} else {
			mentionOnly = parity.IsMentionOnlyOneBot(event.MessageType == "group", event.SelfID, IsMentionedBot(event), userText, currentHasImage || replyHasImage || currentHasMedia || replyHasMedia || replyContext.Prompt != "", hasReply)
		}
		replyToBotMentionOnly = parity.IsReplyToBotMentionOnlyOneBotSegments(event.MessageType == "group", event.SelfID, toolSegs, currentHasImage, replyContext.SenderID)
		contextMap["mention_only"] = mentionOnly
		if mentionOnly {
			contextMap["interaction_guidance"] = parity.MentionOnlyGuidance
		}
	}
	if sender := senderContext(event); len(sender) > 0 {
		if engine != nil && engine.Security != nil {
			principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
			if pErr == nil {
				if nickname, ok := sender["nickname"].(string); ok && nickname != "" {
					decision := evalCtx(principal, security.SourcePlatformMeta, nickname, security.AuditEvent{
						Instance: engine.InstanceID,
						Session:  conn.historyKey(event),
					})
					if decision.IsFailure || decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("发送者昵称 [%s] 包含风险内容或审查异常，已被安全机制隔离剔除", nickname))
						delete(sender, "nickname")
					}
				}
				if card, ok := sender["card"].(string); ok && card != "" {
					decision := evalCtx(principal, security.SourcePlatformMeta, card, security.AuditEvent{
						Instance: engine.InstanceID,
						Session:  conn.historyKey(event),
					})
					if decision.IsFailure || decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
						engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("发送者群名片 [%s] 包含风险内容或审查异常，已被安全机制隔离剔除", card))
						delete(sender, "card")
					}
				}
			}
		}
		if len(sender) > 0 {
			contextMap["sender"] = sender
		}
	}
	contextBytes, _ := json.Marshal(contextMap)

	var session *llm.SessionContext
	var groupSnapshot llm.GroupContextSnapshot
	if engine != nil && engine.SessionManager != nil {
		if conn != nil && conn.mock && conn.isClosed() {
			return
		}
		if wake != nil {
			session = wake.destination.session
		} else {
			session = engine.SessionManager.GetOrCreate(conn.historyKey(event))
		}
		if wake == nil && session != nil && event.GroupID != 0 {
			if groupName != "" {
				session.SetGroupName(groupName)
				engine.SessionManager.SetGroupName(conn.historyKey(event), groupName)
			} else if conn != nil {
				if cachedName := conn.cachedGroupName(event.GroupID); cachedName != "" {
					session.SetGroupName(cachedName)
					engine.SessionManager.SetGroupName(conn.historyKey(event), cachedName)
				}
			}
		}
		if session != nil && tempChat != nil && startEpoch == 0 {
			// No turn was reserved, so the session may not have existed when the
			// event was routed. Pin the epoch the run actually starts from.
			startEpoch = session.Epoch()
		}
		if session != nil && session.Epoch() != startEpoch {
			return
		}
		if wake == nil && event.MessageType == "group" && !(tempChat != nil && tempChat.NoMemory) {
			limit := engine.GroupRawLimit()
			maxChars := engine.GroupRawMaxChars()
			var msgID string
			if event.MessageID != 0 {
				msgID = strconv.FormatInt(int64(event.MessageID), 10)
			}
			groupSnapshot = session.SnapshotGroupContext(limit, maxChars, msgID)
			if !llm.GroupCompactAllowed(engine.Getenv, session.ConversationID) {
				groupSnapshot = llm.WithoutCompactSummary(groupSnapshot)
			}
		}
	}

	// 3. Combine user text, the group running summary, and transport context.
	// Durable prompt is recorded in session history, while running summary, uncompacted
	// raw group messages, and replyContext are transient request context injected into
	// this turn's snapshot only.
	durablePrompt := fmt.Sprintf("User Message: %s", userText)
	if responseContext != "" {
		durablePrompt += fmt.Sprintf("\n\n<response_context>\n%s\n</response_context>", responseContext)
	}
	durablePrompt += fmt.Sprintf("\n\n<system_context>\n%s\n</system_context>", string(contextBytes))

	requestPrompt := fmt.Sprintf("User Message: %s", userText)
	if event.MessageType == "group" {
		requestPrompt += "\n\n<outbound_message_guidance>\n" + tools.NativeMentionGuidance + "\n</outbound_message_guidance>"
	}
	if wake == nil && session != nil && tempChat == nil {
		if deliveryFailure := session.TakeDeliveryFailure(); deliveryFailure != nil {
			deliveryTag := deliveryFailure.FormatDeliveryContext()
			if deliveryTag != "" {
				requestPrompt += fmt.Sprintf("\n\n%s", deliveryTag)
			}
		}
	}
	groupContextStart := len(requestPrompt)
	var vettedSummary string
	if groupSnapshot.RunningSummary != "" {
		vettedSummary = groupSnapshot.RunningSummary
		if engine != nil && engine.Security != nil {
			principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
			if pErr == nil {
				decision := evalCtx(principal, security.SourceGroupContext, groupSnapshot.RunningSummary, security.AuditEvent{
					Instance: engine.InstanceID,
					Session:  conn.historyKey(event),
				})
				if decision.IsFailure {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群 [%d] 摘要因安全审查服务异常被隔离剔除: %s", event.GroupID, decision.SafeSummary))
					vettedSummary = ""
				} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群 [%d] 摘要包含风险内容，已被脱敏替换: category=%s eval_id=%s", event.GroupID, decision.Classification.Category, decision.EvaluationID))
					vettedSummary = decision.SanitizedContent
				} else if decision.Action == security.WatchdogWarn && notice == "" {
					notice = decision.WarningNotice
				}
			}
		}
	}
	if groupSnapshot.CompactDisabled {
		requestPrompt += "\n\n" + llm.GroupCompactStatusPrompt
	}
	if vettedSummary != "" {
		requestPrompt += fmt.Sprintf(
			"\n\n<group_running_summary>\n%s\n</group_running_summary>",
			vettedSummary,
		)
	}
	if recentContext := llm.FormatRecentGroupMessagesContext(groupSnapshot.RecentStructuredMessages); recentContext != "" {
		vettedRecent := recentContext
		if engine != nil && engine.Security != nil {
			principal, pErr := security.NewPrincipal(securityPlatform, strconv.FormatInt(event.UserID, 10))
			if pErr == nil {
				decision := evalCtx(principal, security.SourceGroupContext, recentContext, security.AuditEvent{
					Instance: engine.InstanceID,
					Session:  conn.historyKey(event),
				})
				if decision.IsFailure {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群 [%d] 最近历史消息因安全审查服务异常被隔离剔除: %s", event.GroupID, decision.SafeSummary))
					vettedRecent = ""
				} else if decision.Action == security.WatchdogFilter || decision.Action == security.WatchdogBlock {
					engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("群 [%d] 最近历史消息包含风险内容，已被脱敏替换: category=%s eval_id=%s", event.GroupID, decision.Classification.Category, decision.EvaluationID))
					vettedRecent = decision.SanitizedContent
				} else if decision.Action == security.WatchdogWarn && notice == "" {
					notice = decision.WarningNotice
				}
			}
		}
		if vettedRecent != "" {
			requestPrompt += "\n\n" + vettedRecent
		}
	}
	groupContextEnd := len(requestPrompt)
	if responseContext != "" {
		requestPrompt += fmt.Sprintf("\n\n<response_context>\n%s\n</response_context>", responseContext)
	}
	if len(attachmentGuidance) > 0 {
		contextMap["attachment_guidance"] = attachmentGuidance
		contextBytes, _ = json.Marshal(contextMap)
	}
	requestPrompt += fmt.Sprintf("\n\n<system_context>\n%s\n</system_context>", string(contextBytes))
	if vettedReply != "" {
		requestPrompt += fmt.Sprintf("\n\n<reply_context>\n%s\n</reply_context>", vettedReply)
	}
	var receivedFiles *inboundFileTurn
	if wake == nil {
		receivedFiles = conn.inboundFileTurn(event, session, fileQuotes)
		// Proactive turns cannot call the import tool, so attachments are not offered.
		if !wakeSignals.Proactive {
			requestPrompt += receivedFiles.prompt()
		}
	}

	if wakeSignals.Proactive {
		if engine != nil {
			engine.Log().InfoWithConsoleSummary(logs.SYSTEM, "【触发主动回复逻辑】", "【触发主动回复逻辑】")
		}
		guidance := llm.WrapRuntimeGuidance(proactive.PromptPrefix)
		requestPrompt = fmt.Sprintf("%s\n\n%s", guidance, requestPrompt)
		groupContextStart += len(guidance) + 2
		groupContextEnd += len(guidance) + 2
	}
	if botLoopSoft {
		guidance := llm.WrapRuntimeGuidance(botloop.PromptPrefix)
		requestPrompt = fmt.Sprintf("%s\n\n%s", guidance, requestPrompt)
		groupContextStart += len(guidance) + 2
		groupContextEnd += len(guidance) + 2
	}

	// 4. Call the agent engine with history
	var (
		replyText    string
		replyParts   []string
		receiptText  string
		runResult    llm.AgentRunResult
		finalSticker bool
		deliveries   *llm.PublicReplyLog
	)
	commitAssistantHistory := func(string, bool) {}
	// finalVisible is the rendering (outboundVisible) of the messages the final
	// reply actually sent, empty when it has no comparable plain form.
	var finalVisible []llm.RenderedReply

	owner, ownerType := memory.OwnerForPrivate(strconv.FormatInt(event.UserID, 10))
	if event.MessageType == "group" {
		owner, ownerType = memory.OwnerForGroup(event.GroupID)
	}

	if engine != nil {
		var billingState *llm.BillingRunState
		if wake != nil {
			billingState = wake.billing
			independentBilling = billingState
		} else if engine.BillingClient != nil && engine.BillingConfig.Enabled && !conn.mock && !wakeSignals.Proactive {
			taskID := fmt.Sprintf("qq_%d_%d", event.UserID, event.MessageID)
			if event.PokeID != "" {
				taskID = fmt.Sprintf("qq_%d_%s", event.UserID, event.PokeID)
			}
			billingState = &llm.BillingRunState{
				Platform:      "qq",
				ExternalID:    strconv.FormatInt(event.UserID, 10),
				DisplayName:   senderDisplayName(event),
				TaskID:        taskID,
				BillingActive: true,
			}
		}

		var messages []llm.ChatMessage
		var inputID uint64
		var destination *subagentDestination
		switch {
		case wake != nil:
			destination = wake.destination
			messages = wake.messages()
		case tempChat != nil:
			independentBilling = billingState
			// Temporary dialogues read but never write session history. Their
			// detached children use a distinct FIFO, tied to this session epoch
			// for reset revocation but unrelated to the durable sender's lane.
			messages = session.EphemeralMessages(!tempChat.NoMemory, requestPrompt)
			if session != nil && startEpoch != 0 {
				lane := oneBotTempChatLane()
				tempParent = session.ReserveSubagentCompletionTurn(conn.Context(), lane, startEpoch)
				if tempParent == nil {
					return
				}
				turn = tempParent
				turn.Wait()
				destination = newSubagentDestination(conn, engine, session, startEpoch, lane, event, tempChat)
				destination.tempInput = append([]llm.ChatMessage(nil), messages...)
			}
		default:
			messages, billingState, inputID = session.PrepareTurnMessages(turn, durablePrompt, requestPrompt, billingState)
			if event.MessageType != "group" {
				// Group messages carry their keys in the group buffer instead.
				session.SetHistoryImageKeys(inputID, retainEventImages(event, engine))
			}
			if len(messages) > 0 {
				messages[len(messages)-1].Content = requestPrompt
			}
			if turn != nil && !wakeSignals.Proactive {
				destination = newSubagentDestination(conn, engine, session, startEpoch, oneBotSenderLane(event.UserID), event, nil)
			}
		}

		if tempChat != nil {
			deliveries = llm.NewTransientReplyLog()
		} else {
			deliveries = llm.NewPublicReplyLog(session, startEpoch)
		}
		defer func() {
			if wakeSignals.Proactive {
				deliveries.CommitDelivered()
			}
			deliveries.Finish(turn.Interrupted())
		}()
		// visible is the rendering of the message the platform acknowledged
		// (nil when not comparable), decoration included.
		recordDelivery := func(messages []tools.Msg, visible *llm.RenderedReply) {
			deliveries.NoteConfirmed()
			if deliveredReply := qqDeliveredText(messages); strings.TrimSpace(deliveredReply) != "" {
				deliveries.RecordDelivery(deliveredReply, visible, qqDeliveredImageKeys(messages), func(live bool) {
					if event.MessageType == "group" {
						botName := engine.Getenv("BOT_NAME")
						if botName == "" {
							botName = defaultBotName
						}
						var maxBufferSize int
						if engine.GroupCompactor != nil {
							maxBufferSize = engine.GroupCompactor.MaxBufferSize()
						}
						seq, _ := session.StageGroupCompactSlot(llm.GroupCompactMessage{Role: "assistant", Sender: botName, Content: deliveredReply, Time: llm.FormatMessageTime(time.Now()), ImageKeys: qqDeliveredImageKeys(messages)}, maxBufferSize)
						if live && !wakeSignals.Proactive && turn != nil && turn.StagedGuard() != nil {
							turn.StagedGuard().AddSequence(seq)
						} else {
							session.PromoteGroupCompactSlot(seq, "")
						}
					}
				})
			}
		}
		// Both tool paths share one wire action and one ACK accounting path.
		// Revocable authority must be rechecked after acquiring the socket lock.
		sendHook := func(toolResultJSON string, recheck func() error) error {
			var toolOutput struct {
				Messages                []tools.Msg `json:"messages"`
				SuppressAutoMention     bool        `json:"suppress_auto_mention"`
				UseFrostAgentDecoration *bool       `json:"use_frostagent_decoration"`
			}
			if err := json.Unmarshal([]byte(toolResultJSON), &toolOutput); err != nil {
				engine.Log().Error(logs.WEBSOCKET, fmt.Sprintf("SendHook: 解析 send_message 结果失败: %v", err))
				return fmt.Errorf("解析 send_message 结果失败: %w", err)
			}
			if err := validateQuoteMessages(conn, toolOutput.Messages, conn.historyKey(event)); err != nil {
				engine.Log().Warn(logs.WEBSOCKET, fmt.Sprintf("SendHook: 引用消息校验未通过: %v", err))
				return err
			}
			oneBotSegments, err := tools.BuildOneBotMessage(toolOutput.Messages)
			if err != nil {
				return fmt.Errorf("组装 OneBot 消息失败: %w", err)
			}
			if len(oneBotSegments) == 0 {
				return fmt.Errorf("消息内容为空")
			}
			if event.MessageType == "group" && (toolOutput.UseFrostAgentDecoration == nil || *toolOutput.UseFrostAgentDecoration) {
				decorationEvent := event
				if toolOutput.SuppressAutoMention {
					decorationEvent.UserID = 0
				}
				oneBotSegments = wrapGroupReply(oneBotSegments, decorationEvent, engine.Scope)
			}
			botAction := model.OneBotAction{
				Action: action,
				Params: map[string]any{
					type1:     id,
					"message": oneBotSegments,
				},
				Echo:     echo,
				TempChat: origin,
				Model:    dialogueArchiveModel(routeSnapshot, routeScope),
			}
			if turn.Interrupted() || (session != nil && session.Epoch() != startEpoch) {
				return errors.New("会话已重置，取消发送中间消息")
			}
			ackResp, err := sendAction(botAction, recheck)
			if (err != nil && turn.Interrupted()) || (session != nil && session.Epoch() != startEpoch) {
				return errors.New("会话已重置，取消发送中间消息")
			}
			if err != nil {
				engine.Log().Error(logs.WEBSOCKET, fmt.Sprintf("SendHook: 消息发送未送达: action=%s retcode=%d err=%v", action, ackResp.RetCode, err))
				return err
			}
			conn.rememberActionMessageSession(ackResp, conn.historyKey(event))
			conn.recordBotMessageRef(conn.historyKey(event), botAction, ackResp, true)
			var visible *llm.RenderedReply
			if rendered, ok := outboundVisible(oneBotSegments); ok {
				visible = &rendered
			}
			recordDelivery(toolOutput.Messages, visible)
			return nil
		}

		commitAssistantHistory = func(replyText string, alreadyStaged bool) {
			if session == nil || tempChat != nil {
				return
			}
			session.WithEpochCommit(startEpoch, func() {
				if strings.TrimSpace(replyText) == "" {
					trimSessionHistory(tempChat, engine, session, routeScope)
					return
				}

				// alreadyStaged marks the archive of the tool deliveries themselves
				// (the model's own final was empty), which always replaces them.
				// Otherwise history keeps the raw final and only its rendered plain
				// text decides whether it restates the replies already delivered.
				var committed bool
				if alreadyStaged {
					committed = deliveries.CommitDeliveredFinal(replyText, turn.Interrupted())
				} else {
					committed = deliveries.CommitFinalVisible(replyText, finalVisible, turn.Interrupted())
				}
				if !committed {
					return
				}
				trimSessionHistory(tempChat, engine, session, routeScope)

				if event.MessageType == "group" {
					var msgID string
					if event.MessageID != 0 {
						msgID = strconv.FormatInt(int64(event.MessageID), 10)
					}
					if turn != nil && turn.StagedGuard() != nil {
						turn.StagedGuard().Promote()
					} else if msgID != "" {
						session.PromoteGroupCompactMessage(msgID)
					}
					botReply := extractBotReplyText(replyText)
					if !alreadyStaged && strings.TrimSpace(botReply) != "" {
						botName := engine.Getenv("BOT_NAME")
						if botName == "" {
							botName = defaultBotName
						}
						var maxBufferSize int
						if engine.GroupCompactor != nil {
							maxBufferSize = engine.GroupCompactor.MaxBufferSize()
						}
						session.AppendGroupCompactMessage(
							llm.GroupCompactMessage{
								Role:    "assistant",
								Sender:  botName,
								Content: strings.TrimSpace(botReply),
								Time:    llm.FormatMessageTime(time.Now()),
							},
							maxBufferSize,
						)
						if engine.GroupCompactor != nil && !conn.mock {
							engine.GroupCompactor.TriggerWithScope(session, owner, routeScope)
						}
					}
				}

				if runResult.MemoryWritten {
					engine.Log().InfoWithConsoleSummary(logs.SYSTEM, "本轮已通过 memory.write 处理记忆，跳过自动提取累计", "本轮已通过 memory.write 处理记忆，跳过自动提取累计")
				} else if strings.TrimSpace(userText) != "" && !conn.mock {
					if event.MessageType == "group" {
						groupIDStr := strconv.FormatInt(event.GroupID, 10)
						userIDStr := strconv.FormatInt(event.UserID, 10)
						speakerName := senderDisplayName(event)
						msgID := ""
						if event.MessageID != 0 {
							msgID = strconv.FormatInt(int64(event.MessageID), 10)
						}
						engine.EnqueueExtractionTurn(session, []memory.PendingExtractionItem{
							{
								Owner:            owner,
								OwnerType:        memory.OwnerGroup,
								ScopeType:        memory.ScopeGroup,
								GroupID:          groupIDStr,
								SpeakerID:        userIDStr,
								SpeakerName:      speakerName,
								Route:            core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
								Message:          core.ChatMessage{Role: core.RoleUser, Content: memoryText},
								ImageDescription: memoryImageDescription,
								MediaDescription: memoryMediaDescription,
								MessageID:        msgID,
							},
							{
								Owner:       owner,
								OwnerType:   memory.OwnerGroup,
								ScopeType:   memory.ScopeGroup,
								GroupID:     groupIDStr,
								SpeakerID:   userIDStr,
								SpeakerName: speakerName,
								Route:       core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
								Message:     core.ChatMessage{Role: core.RoleAssistant, Content: replyText},
								MessageID:   msgID,
							},
						})
					} else {
						engine.EnqueueExtractionTurn(session, []memory.PendingExtractionItem{
							{
								Owner:     owner,
								OwnerType: ownerType,
								ScopeType: memory.ScopePrivate,
								Route:     core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
								Message:   core.ChatMessage{Role: core.RoleUser, Content: userText},
							},
							{
								Owner:     owner,
								OwnerType: ownerType,
								ScopeType: memory.ScopePrivate,
								Route:     core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
								Message:   core.ChatMessage{Role: core.RoleAssistant, Content: replyText},
							},
						})
					}
				}
			})
		}

		var runCtx context.Context
		if wake != nil {
			runCtx = wake.ctx
		} else if conn.mock || tempChat != nil {
			runCtx = conn.Context()
		}
		stopThinking := func() {}
		if wake == nil {
			stopThinking = conn.startThinkingStatus(event, engine, turn)
		}
		defer stopThinking()
		var refreshPrompt func(context.Context) (llm.PromptRefresh, error)
		if wake == nil && event.MessageType == "group" && session != nil && tempChat == nil {
			refreshPrompt = func(ctx context.Context) (llm.PromptRefresh, error) {
				snapshot := session.SnapshotGroupContext(engine.GroupRawLimit(), engine.GroupRawMaxChars(), strconv.FormatInt(int64(event.MessageID), 10))
				groupContext, notice, err := engine.GroupContextPrompt(ctx, llm.RunContext{SessionID: conn.historyKey(event), ActorPlatform: securityPlatform, ActorUserID: strconv.FormatInt(event.UserID, 10), Mock: conn.mock}, snapshot)
				prompt := requestPrompt[:groupContextStart] + groupContext + requestPrompt[groupContextEnd:]
				return llm.PromptRefresh{Content: prompt, SecurityNotice: notice}, err
			}
		}
		run := llm.RunContext{
			Turn:        turn,
			TempChat:    tempChat,
			Context:     runCtx,
			Epoch:       startEpoch,
			SessionID:   conn.historyKey(event),
			Owner:       owner,
			OwnerType:   ownerType,
			ActorUserID: strconv.FormatInt(event.UserID, 10),
			MemorySource: memory.GroupMessage{Content: memoryText, ImageDescription: memoryImageDescription, MediaDescription: memoryMediaDescription,
				MessageID: memoryMessageID, SenderID: strconv.FormatInt(event.UserID, 10)},
			ActorPlatform:       securityPlatform,
			IncomingUserMessage: wake == nil && !conn.mock,
			AdapterID:           "onebot",
			InstanceID:          engine.InstanceID,
			SendHook:            func(payload string) error { return sendHook(payload, nil) },
			CheckedSendHook:     sendHook,
			RefreshPrompt:       refreshPrompt,
			DialogueAttachments: nativeParts,
			PlatformActionHook:  conn.qqActionHookSent(origin, dialogueArchiveModel(routeSnapshot, routeScope), event, turn, recordDelivery, engine),
			FinalReplyText:      plainFinalReplyText,
			CanReplyToMessage: func(messageID string) bool {
				mid, ok := numericMessageID(messageID)
				return ok && conn.messageSessionMatches(mid, conn.historyKey(event))
			},
			ObservationScope: conn.generation,
			LoadObservedSticker: func(ctx context.Context, messageID string, stickerIndex int) ([]byte, error) {
				return conn.loadObservedSticker(ctx, event, replyContext, segments, messageID, stickerIndex)
			},
			LoadObservedImage: func(ctx context.Context, messageID string, imageIndex int) ([]byte, error) {
				return conn.loadObservedImage(ctx, event, replyContext, segments, messageID, imageIndex)
			},
			ImportReceivedFile:    receivedFiles.importFile,
			Billing:               billingState,
			RouteScope:            routeScope,
			RouteSnapshot:         routeSnapshot,
			SecurityNotice:        notice,
			Mock:                  conn.mock,
			Proactive:             wakeSignals.Proactive,
			ProactiveStickerOnly:  wakeSignals.StickerOnly,
			ReplyToBotMentionOnly: replyToBotMentionOnly,
		}
		if destination != nil {
			run.SubagentCompletion = destination.complete
			run.SubagentScope = conn.Context()
		}
		if wake != nil {
			// The wake has no incoming attachments or originating turn hooks.
			run.ImportReceivedFile = nil
			run.LoadObservedImage = nil
			run.LoadObservedSticker = nil
			run.PlatformActionHook = wake.limitPlatformAction(run.PlatformActionHook)
		}
		runResult = engine.RunMessagesWithContext(messages, run)
		stopThinking()
		deliveries.SetFinalMessage(runResult.FinalMessage)
		replyText = filterStructuredSegmentMarks(runResult.Content)
		multiSegment := replyformat.Enabled(engine.Getenv)
		if wakeSignals.Proactive {
			replyText = filterProactiveStickerCQ(replyText)
		}
		if structured, _ := parseFinalMessages(replyText); len(structured) == 0 {
			replyParts = replyformat.SplitLimited(replyText, multiSegment, replyformat.ParseLimit(engine.Getenv(replyformat.LimitEnvKey)))
			replyText = strings.Join(replyParts, "\n\n")
		}
		if !validDelivery() || turn.Interrupted() || (session != nil && session.Epoch() != startEpoch) {
			return
		}

		if runResult.Banned {
			if wake != nil {
				// No ban notice or deferred receipt for a revoked completion.
				billingReported.Store(true)
				return
			}
			if session != nil && tempChat == nil {
				session.DropMessage(inputID)
				if event.MessageType == "group" {
					var msgID string
					if event.MessageID != 0 {
						msgID = strconv.FormatInt(int64(event.MessageID), 10)
					}
					var guard *llm.StagedGroupCompactGuard
					if turn != nil {
						guard = turn.StagedGuard()
					}
					engine.DropRejectedGroupMessage(session, guard, msgID, strconv.FormatInt(event.UserID, 10))
					if engine != nil && engine.GroupCompactor != nil {
						engine.PauseOnStorageError(engine.GroupCompactor.RollbackPersistence(owner, session.GroupRunningSummary()))
					}
				}
			}
			if !wakeSignals.Proactive {
				sendDirectReply(action, type1, id, echo, event, conn, runResult.Content, turn)
			}
			return
		}

		// A failed wake cannot safely summarize its report. Deliver a local,
		// ticket-correlated outcome with precisely the task's settled receipt.
		wakeFailed := wake != nil && !runResult.Silent && (runResult.Error != nil || runResult.LLMFailed || runResult.OutputBlocked)
		if wakeFailed {
			replyText = wake.failureNotice(runResult.Error)
			replyParts = []string{replyText}
			deliveries.SetFinalMessage(nil)
			receiptText = engine.UnreportedBillingReceipt(wake.ctx, billingState)
		} else if billingState != nil && billingState.BillingActive {
			receipt := billingState.Receipt()
			if wake == nil && runResult.Error != nil && receipt.IterationsBilled == 0 {
				// 首次迭代即失败且无任何消费记录，不污染历史并直接回复
				if inputID != 0 {
					session.DropMessage(inputID)
				}
				if wake == nil && conn.allowLLMErrorReply(runResult) {
					sendDirectReply(action, type1, id, echo, event, conn, runResult.Content, turn)
				}
				return
			}
			receiptText = billing.FormatReceipt(
				receipt.TotalBilledMinor,
				runResult.Usage.PromptTokens,
				runResult.Usage.CompletionTokens,
				receipt.LastBalanceMinor,
				receipt.WelcomeGranted,
			)
		}

		if wakeSignals.Proactive && (runResult.Error != nil || runResult.OutputBlocked) {
			trimSessionHistory(tempChat, engine, session, routeScope)
			engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("OneBot: 主动回复执行异常或输出被拦截，静默丢弃: session=%s, err=%v, blocked=%v", conn.historyKey(event), runResult.Error, runResult.OutputBlocked))
			return
		}

		if wake == nil && !conn.allowLLMErrorReply(runResult) {
			trimSessionHistory(tempChat, engine, session, routeScope)
			if receiptText == "" {
				return
			}
			// Suppress only the LLM error body; settled usage still needs a receipt.
			replyText = ""
			replyParts = nil
		}

		// A deliberate terminal silence keeps only the user turn in history. It
		// never emits an empty OneBot message or feeds the turn into automatic
		// memory extraction.
		if runResult.Silent {
			// Text already delivered by send_message before a terminal stay_silent
			// is real conversation history; commit it so the next turn sees it.
			// Turns without delivered text keep the original silence behaviour.
			if deliveries.Text() != "" {
				deliveries.CommitDelivered()
			}
			trimSessionHistory(tempChat, engine, session, routeScope)
			if event.MessageType == "group" && !runResult.Banned && tempChat == nil {
				var msgID string
				if event.MessageID != 0 {
					msgID = strconv.FormatInt(int64(event.MessageID), 10)
				}
				if turn != nil && turn.StagedGuard() != nil {
					turn.StagedGuard().Promote()
				} else if msgID != "" {
					session.PromoteGroupCompactMessage(msgID)
				}
				if engine != nil && engine.GroupCompactor != nil && !conn.mock {
					engine.GroupCompactor.TriggerWithScope(session, owner, routeScope)
				}
			}
			// The extraction turn records what the bot actually said when it spoke
			// before stay_silent; [stay_silent] is used only for a genuine silence.
			silentRecord := "[stay_silent]"
			if spoken := deliveries.SpokeText(); spoken != "" {
				silentRecord = spoken
			}
			if runResult.StaySilentCalled && !conn.mock && tempChat == nil && strings.TrimSpace(userText) != "" && !runResult.MemoryWritten {
				if event.MessageType == "group" {
					groupIDStr := strconv.FormatInt(event.GroupID, 10)
					userIDStr := strconv.FormatInt(event.UserID, 10)
					speakerName := senderDisplayName(event)
					msgID := ""
					if event.MessageID != 0 {
						msgID = strconv.FormatInt(int64(event.MessageID), 10)
					}
					engine.EnqueueExtractionTurnAtEpoch(session, startEpoch, []memory.PendingExtractionItem{
						{
							Owner:            owner,
							OwnerType:        memory.OwnerGroup,
							ScopeType:        memory.ScopeGroup,
							GroupID:          groupIDStr,
							SpeakerID:        userIDStr,
							SpeakerName:      speakerName,
							Route:            core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
							Message:          core.ChatMessage{Role: core.RoleUser, Content: memoryText},
							ImageDescription: memoryImageDescription,
							MediaDescription: memoryMediaDescription,
							MessageID:        msgID,
						},
						{
							Owner:       owner,
							OwnerType:   memory.OwnerGroup,
							ScopeType:   memory.ScopeGroup,
							GroupID:     groupIDStr,
							SpeakerID:   userIDStr,
							SpeakerName: speakerName,
							Route:       core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
							Message:     core.ChatMessage{Role: core.RoleAssistant, Content: silentRecord},
							MessageID:   msgID,
						},
					})
				} else {
					engine.EnqueueExtractionTurnAtEpoch(session, startEpoch, []memory.PendingExtractionItem{
						{
							Owner:     owner,
							OwnerType: ownerType,
							ScopeType: memory.ScopePrivate,
							Route:     core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
							Message:   core.ChatMessage{Role: core.RoleUser, Content: userText},
						},
						{
							Owner:     owner,
							OwnerType: ownerType,
							ScopeType: memory.ScopePrivate,
							Route:     core.RouteContext{Platform: routeScope.Platform, GroupID: routeScope.GroupID},
							Message:   core.ChatMessage{Role: core.RoleAssistant, Content: silentRecord},
						},
					})
				}
			}
			engine.Log().Info(logs.SYSTEM, fmt.Sprintf("本轮保持沉默: session=%s", conn.historyKey(event)))
			return
		}

		// After a confirmed send_message in this turn, a placeholder final such as
		// "(empty)" is not a second reply: drop it so the delivered text alone is
		// committed and nothing extra is sent.
		if deliveries.SpokeText() != "" && llm.IsPlaceholderFinal(replyText) {
			engine.Log().Info(logs.SYSTEM, fmt.Sprintf("本轮已送达回复，占位式最终文本已丢弃: session=%s", conn.historyKey(event)))
			replyText = ""
			// replyParts is derived from the placeholder earlier; clear it too so a
			// billing receipt is sent alone rather than appended to "(empty)".
			replyParts = nil
		}

		// Some OpenAI-compatible providers use a null assistant content when
		// they finish without text or tool calls. Do not turn that malformed
		// terminal response into an empty group message with an @ mention.
		if strings.TrimSpace(replyText) == "" {
			if deliveredText := deliveries.Text(); deliveredText != "" {
				commitAssistantHistory(deliveredText, true)
			} else {
				trimSessionHistory(tempChat, engine, session, routeScope)
				if event.MessageType == "group" && !runResult.Banned && tempChat == nil {
					var msgID string
					if event.MessageID != 0 {
						msgID = strconv.FormatInt(int64(event.MessageID), 10)
					}
					if turn != nil && turn.StagedGuard() != nil {
						turn.StagedGuard().Promote()
					} else if msgID != "" {
						session.PromoteGroupCompactMessage(msgID)
					}
					if engine != nil && engine.GroupCompactor != nil && !conn.mock {
						engine.GroupCompactor.TriggerWithScope(session, owner, routeScope)
					}
				}
			}
			if receiptText == "" {
				engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("本轮收到空最终回复，跳过发送: session=%s", conn.historyKey(event)))
				return
			}
		}
	} else {
		replyText = conn.Scope.Log().ReportError(logs.SYSTEM, "消息处理失败：引擎未初始化", nil)
		sendDirectReply(action, type1, id, echo, event, conn, replyText, turn)
		return
	}

	// 5. Prepare the final message for OneBot by parsing the engine's response.
	// (Note: Terminal model output security inspection is centrally owned by llm.Engine at StageModelOutput).
	var finalMessage any

	localNotice := false
	finalMessages, parseErr := parseFinalMessages(replyText)
	if parseErr == nil {
		for _, message := range finalMessages {
			if (message.IsSticker || message.Type == "mface") && sticker.ActivityLevel(engine.Getenv(sticker.ActivityEnvKey)) == 0 {
				replyText = "表情包发送功能已被禁用，请管理员在 FrostAgent 后端启用此功能。"
				localNotice = true
				finalMessages = nil
				break
			}
			if message.Type == "image" && message.IsSticker || message.Type == "mface" {
				finalSticker = true
			}
		}
	}
	// Only text the model produced carries its model: failed runs, blocked
	// output and a bare billing receipt are locally generated.
	finalReplyModel := ""
	if !localNotice && runResult.Error == nil && !runResult.LLMFailed && !runResult.OutputBlocked &&
		(strings.TrimSpace(replyText) != "" || len(finalMessages) > 0) {
		finalReplyModel = finalReplyArchiveModel(routeSnapshot, routeScope)
	}
	if !conn.mock && !wakeSignals.Proactive && nativeQQFinal(finalMessages) {
		// The backend-appended receipt is the last message; identify it by that
		// position, never by text, since the model may have written the same words.
		receiptIndex := -1
		if receiptText != "" {
			finalMessages = append(finalMessages, tools.Msg{Type: "plain", Text: receiptText})
			receiptIndex = len(finalMessages) - 1
		}
		request, _ := json.Marshal(tools.QQRequest{Action: "send", Arguments: tools.QQArguments{Messages: finalMessages}})
		turn.AwaitDelivery(func() {
			var acknowledged []tools.Msg
			var nativeVisible []llm.RenderedReply
			nativeVisibleKnown := true
			confirmedMessages := 0
			result, err := conn.qqActionHookSent(origin, finalReplyModel, event, turn, func(messages []tools.Msg, visible *llm.RenderedReply) {
				stickerSent := false
				receiptOnly, withReceipt := true, false
				for _, m := range messages {
					stickerSent = stickerSent || m.IsSticker || m.Type == "mface"
					position := confirmedMessages
					confirmedMessages++
					if position == receiptIndex {
						billingReported.Store(true)
						withReceipt = true
						continue
					}
					receiptOnly = false
					acknowledged = append(acknowledged, m)
				}
				// A billing receipt is not model output: a message made only of it
				// is ignored, and one that carries it after the reply is compared
				// without it.
				switch {
				case receiptOnly && withReceipt:
				case visible == nil:
					nativeVisibleKnown = false
				case withReceipt:
					if !strings.HasSuffix(visible.Text, receiptText) {
						nativeVisibleKnown = false
						break
					}
					trimmed := *visible
					trimmed.Text = strings.TrimSuffix(trimmed.Text, receiptText)
					nativeVisible = append(nativeVisible, trimmed)
				default:
					nativeVisible = append(nativeVisible, *visible)
				}
				engine.RecordBotMessage(stickerSent)
				engine.ObserveFinalACK(&runResult)
				if wake == nil {
					deliveries.RecordFinalProgress(qqDeliveredText(acknowledged), turn)
				} else {
					deliveries.RecordFinalProgress(qqDeliveredText(acknowledged), nil)
				}
			}, engine)(turn.Context(), string(request))
			var status struct {
				OK bool `json:"ok"`
			}
			_ = json.Unmarshal([]byte(result.Content), &status)
			if err == nil && status.OK {
				if nativeVisibleKnown {
					finalVisible = nativeVisible
				}
				commitAssistantHistory(replyText, false)
				return
			}
			if err != nil && len(acknowledged) == 0 {
				errorReply := engine.Log().ReportError(logs.WEBSOCKET, "组装消息失败", err, conn.historyKey(event))
				sendDirectReply(action, type1, id, echo, event, conn, errorReply, turn)
				return
			}
			if len(acknowledged) > 0 && tempChat == nil {
				recordPartialReply(session, engine, startEpoch, event.MessageType == "group", qqDeliveredText(acknowledged), qqDeliveredImageKeys(acknowledged)...)
			}
			if session != nil && tempChat == nil {
				reason := result.Content
				if err != nil {
					reason = err.Error()
				}
				session.SetDeliveryFailure(llm.DeliveryFailure{Platform: "onebot", Action: "qq.send", Wording: reason})
				trimSessionHistory(tempChat, engine, session)
			}
		})
		return
	}

	if len(finalMessages) > 0 {
		// A. It's a tool call JSON
		engine.Log().Debug(logs.WEBSOCKET, "解析工具调用 JSON 成功，准备组装富文本消息")
		if err := validateQuoteMessages(conn, finalMessages, conn.historyKey(event)); err != nil {
			errorReply := engine.Log().ReportError(logs.WEBSOCKET, "引用消息校验失败", err, conn.historyKey(event))
			if wakeSignals.Proactive {
				trimSessionHistory(tempChat, engine, session, routeScope)
				return
			}
			sendDirectReply(action, type1, id, echo, event, conn, errorReply, turn)
			return
		}
		oneBotSegments, buildErr := tools.BuildOneBotMessage(finalMessages)
		if buildErr != nil {
			errorReply := engine.Log().ReportError(logs.WEBSOCKET, "组装消息失败", buildErr, conn.historyKey(event))
			if wakeSignals.Proactive {
				trimSessionHistory(tempChat, engine, session, routeScope)
				return
			}
			sendDirectReply(action, type1, id, echo, event, conn, errorReply, turn)
			return
		}
		if len(oneBotSegments) > 0 {
			// Decorate once, from a single read of the hot config, then append the
			// receipt: the reply/@ prefix never depends on it.
			if event.MessageType == "group" {
				oneBotSegments = wrapGroupReply(oneBotSegments, event, engine.Scope)
			}
			if rendered, ok := outboundVisible(oneBotSegments); ok {
				finalVisible = []llm.RenderedReply{rendered}
			}
			if receiptText != "" {
				oneBotSegments = append(oneBotSegments, tools.OneBotSegment{
					Type: "text",
					Data: map[string]any{"text": "\n\n" + receiptText},
				})
			}
			finalMessage = oneBotSegments
		} else {
			displayText := replyText
			if receiptText != "" {
				displayText = displayText + "\n\n" + receiptText
			}
			finalMessage = displayText
		}
	}

	// 6. Build and send the final OneBot Action, waiting for platform ACK response
	botAction := model.OneBotAction{
		Action: action,
		Params: map[string]any{
			type1:     id,
			"message": finalMessage, // Use the processed finalMessage
		},
		Echo:     echo,
		TempChat: origin,
		Model:    finalReplyModel,
	}

	if turn.Interrupted() || (session != nil && session.Epoch() != startEpoch) {
		return
	}
	turn.AwaitDelivery(func() {
		actions := []model.OneBotAction{botAction}
		if len(finalMessages) == 0 {
			if replyParts == nil && strings.TrimSpace(replyText) != "" {
				replyParts = []string{replyText}
			}
			actions = nil
			for index, part := range replyformat.WithReceipt(replyParts, receiptText) {
				var body any = part
				// Only the first segment of a turn carries the reply/@ decoration;
				// later segments are plain messages that do not inherit it.
				if index == 0 && event.MessageType == "group" && strings.TrimSpace(replyText) != "" {
					base := []tools.OneBotSegment{{Type: "text", Data: map[string]any{"text": part}}}
					if engine.Getenv("ENABLE_AT_IN_GROUP_MSG") == "true" || engine.Getenv("ENABLE_REPLY_IN_GROUP_MSG") == "true" {
						body = wrapGroupReply(base, event, engine.Scope)
					}
				}
				actions = append(actions, model.OneBotAction{Action: action, Params: map[string]any{type1: id, "message": body}, Echo: echo, TempChat: origin, Model: finalReplyModel})
			}
		}
		var delivered []string
		var deliveredVisible []llm.RenderedReply
		visibleKnown := true
		completed := false
		defer func() {
			if !completed && len(delivered) > 0 && tempChat == nil {
				recordPartialReply(session, engine, startEpoch, event.MessageType == "group", strings.Join(delivered, "\n\n"))
			}
		}()
		var ackResp oneBotAPIResponse
		var err error
		for index, partAction := range actions {
			if turn.Interrupted() || (session != nil && session.Epoch() != startEpoch) {
				return
			}
			if index == len(actions)-1 {
				billingReported.Store(receiptText != "")
			}
			ackResp, err = sendAction(partAction)
			if err != nil {
				break
			}
			conn.rememberActionMessageSession(ackResp, conn.historyKey(event))
			conn.recordBotMessageRef(conn.historyKey(event), partAction, ackResp, false)
			if index < len(replyParts) {
				delivered = append(delivered, replyParts[index])
				if visible, ok := outboundVisible(outboundMessageBody(partAction.Params)); ok {
					// The receipt rides on the last part but is not model output.
					if receiptText != "" && index == len(replyParts)-1 {
						visible.Text = strings.TrimSuffix(visible.Text, "\n\n"+receiptText)
					}
					deliveredVisible = append(deliveredVisible, visible)
				} else {
					visibleKnown = false
				}
				if wake == nil {
					deliveries.RecordFinalProgress(strings.Join(delivered, "\n\n"), turn)
				} else {
					deliveries.RecordFinalProgress(strings.Join(delivered, "\n\n"), nil)
				}
			}
			if !conn.mock && (strings.TrimSpace(replyText) != "" || receiptText != "") {
				engine.RecordBotMessage(finalSticker)
				engine.ObserveFinalACK(&runResult)
			}
		}
		if (err != nil && turn.Interrupted()) || (session != nil && session.Epoch() != startEpoch) {
			return
		}
		if err == nil {
			completed = true
			if len(finalMessages) == 0 && visibleKnown {
				finalVisible = deliveredVisible
			}
			// 只有平台确认发送成功 (status == "ok", retcode == 0) 后才提交 assistant 历史与记忆
			commitAssistantHistory(replyText, false)
		} else {
			// Do not record the failed suffix. The deferred callback preserves
			// any acknowledged prefix without automatic memory extraction.
			if wake == nil && event.MessageType == "group" && session != nil && tempChat == nil && len(delivered) == 0 {
				var msgID string
				if event.MessageID != 0 {
					msgID = strconv.FormatInt(int64(event.MessageID), 10)
				}
				var guard *llm.StagedGroupCompactGuard
				if turn != nil {
					guard = turn.StagedGuard()
				}
				engine.DropRejectedGroupMessage(session, guard, msgID, strconv.FormatInt(event.UserID, 10))
			}
			reason := strings.TrimSpace(ackResp.Wording)
			if reason == "" {
				reason = strings.TrimSpace(ackResp.Message)
			}
			if reason == "" && ackResp.RetCode != 0 {
				reason = fmt.Sprintf("retcode %d", ackResp.RetCode)
			}
			if reason == "" {
				reason = err.Error()
			}
			if session != nil && tempChat == nil {
				session.SetDeliveryFailure(llm.DeliveryFailure{
					Platform: "onebot",
					Action:   action,
					RetCode:  ackResp.RetCode,
					Message:  ackResp.Message,
					Wording:  reason,
				})
				if engine != nil {
					trimSessionHistory(tempChat, engine, session, routeScope)
				}
			}
			engine.Log().Error(logs.WEBSOCKET, fmt.Sprintf("OneBot 消息未送达: action=%s retcode=%d reason=%s err=%v", action, ackResp.RetCode, reason, err))
		}
	})
}

// attachmentRoute keeps the configured mode distinct from the resolved target.
func attachmentRoute(engine *llm.Engine, snapshot *modelrouter.Snapshot, scope modelrouter.Scope,
	workload modelrouter.Workload, provider core.LLMProvider, disabled, unavailable string,
) (modelrouter.BindingMode, modelrouter.Target, string) {
	if snapshot == nil {
		if provider != nil {
			return modelrouter.BindingModel, modelrouter.Target{}, ""
		}
		return modelrouter.BindingDisabled, modelrouter.Target{}, disabled
	}
	mode, err := snapshot.BindingMode(workload, scope)
	if err == nil && mode == modelrouter.BindingDisabled {
		return mode, modelrouter.Target{}, disabled
	}
	var target modelrouter.Target
	if err == nil {
		target, err = snapshot.Resolve(workload, scope)
		if err == nil && ((mode == modelrouter.BindingModel && provider == nil) ||
			(mode == modelrouter.BindingFollowDialogue && engine.Provider == nil)) {
			err = errors.New("model provider is unavailable")
		}
	}
	if err != nil {
		reportAttachmentRouteFailure(engine, workload, err)
		return modelrouter.BindingDisabled, modelrouter.Target{}, unavailable
	}
	return mode, target, ""
}

func reportAttachmentRouteFailure(engine *llm.Engine, workload modelrouter.Workload, err error) {
	engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s 模型路由不可用: %v", workload, err))
}

func sendDirectReply(action, type1, id, echo string, event model.OneBotEvent, conn *wsConnection, text string, turns ...*llm.SessionTurn) {
	sendDirectReplyFor(nil, action, type1, id, echo, event, conn, text, turns...)
}

// sendDirectReplyFor sends a plain reply; origin marks it as belonging to a
// temporary conversation, which keeps it out of the chat archive.
func sendDirectReplyFor(origin *model.TempChatOrigin, action, type1, id, echo string, event model.OneBotEvent, conn *wsConnection, text string, turns ...*llm.SessionTurn) {
	var turn *llm.SessionTurn
	if len(turns) > 0 {
		turn = turns[0]
	}
	var finalMessage interface{}
	if event.MessageType == "group" {
		enableAt := conn.Getenv("ENABLE_AT_IN_GROUP_MSG") == "true"
		enableReply := conn.Getenv("ENABLE_REPLY_IN_GROUP_MSG") == "true"
		if enableAt || enableReply {
			textSeg := tools.OneBotSegment{
				Type: "text",
				Data: map[string]interface{}{"text": text},
			}
			finalMessage = wrapGroupReply([]tools.OneBotSegment{textSeg}, event, conn.Scope)
		} else {
			finalMessage = text
		}
	} else {
		finalMessage = text
	}

	botAction := model.OneBotAction{
		Action: action,
		Params: map[string]interface{}{
			type1:     id,
			"message": finalMessage,
		},
		Echo:     echo,
		TempChat: origin,
	}

	if origin != nil {
		// Temporary replies must stay findable by /msgid and by quote guidance, so
		// the ACK carrying the message ID is awaited. Callers may be the read loop
		// that delivers ACKs, so the wait cannot block them. These replies still
		// skip the chat archive.
		go func() {
			response, err := conn.sendActionAndWaitTurn(botAction, actionACKTimeout(conn.Scope), turn)
			if err != nil {
				conn.Log().Error(logs.WEBSOCKET, fmt.Sprintf("发送直接回复失败: %v", err))
				return
			}
			conn.recordBotMessageRef(conn.historyKey(event), botAction, response, false)
		}()
		return
	}
	actionBytes, _ := json.Marshal(botAction)
	if err := conn.writeTurnMessage(websocket.TextMessage, actionBytes, turn); err != nil {
		conn.Log().Error(logs.WEBSOCKET, fmt.Sprintf("发送直接回复失败: %v", err))
	} else {
		conn.recordHistoryAction(botAction, oneBotAPIResponse{}, "sent")
	}
}

func captureGroupCompactText(event model.OneBotEvent, text string, engine *llm.Engine) {
	if engine == nil || event.GroupID <= 0 || strings.TrimSpace(text) == "" {
		return
	}
	session := engine.SessionManager.GetOrCreate(historyKey(event))
	var msgID string
	if event.MessageID != 0 {
		msgID = strconv.FormatInt(int64(event.MessageID), 10)
	}
	var maxBufferSize int
	if engine.GroupCompactor != nil {
		maxBufferSize = engine.GroupCompactor.MaxBufferSize()
	}
	session.AppendGroupCompactMessage(
		llm.GroupCompactMessage{
			Role:      "user",
			Sender:    senderDisplayName(event),
			SenderID:  strconv.FormatInt(event.UserID, 10),
			Content:   strings.TrimSpace(text),
			MessageID: msgID,
			Time:      llm.FormatMessageTime(time.Now()),
			ImageKeys: retainEventImages(event, engine),
		},
		maxBufferSize,
	)
	if engine.GroupCompactor != nil {
		owner, _ := memory.OwnerForGroup(event.GroupID)
		engine.GroupCompactor.TriggerWithScope(session, owner, oneBotRouteScope(event))
	}
}

func captureGroupCompactMessage(event model.OneBotEvent, engine *llm.Engine) {
	if engine == nil || event.GroupID <= 0 {
		return
	}
	segments := ParseMessageSegments(event.Message)
	visibleText := extractUserText(segments)
	captureGroupCompactText(event, visibleText, engine)
}

func stageGroupCompactText(event model.OneBotEvent, text string, engine *llm.Engine) *llm.StagedGroupCompactGuard {
	if engine == nil || event.GroupID <= 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	session := engine.SessionManager.GetOrCreate(historyKey(event))
	var msgID string
	if event.MessageID != 0 {
		msgID = strconv.FormatInt(int64(event.MessageID), 10)
	}
	var maxBufferSize int
	if engine.GroupCompactor != nil {
		maxBufferSize = engine.GroupCompactor.MaxBufferSize()
	}
	onPromote := func() {
		if engine.GroupCompactor != nil {
			owner, _ := memory.OwnerForGroup(event.GroupID)
			routeScope := oneBotRouteScope(event)
			engine.GroupCompactor.TriggerWithScope(session, owner, routeScope)
		}
	}
	guard, _ := session.StageGroupCompactWithGuard(
		llm.GroupCompactMessage{
			Role:      "user",
			Sender:    senderDisplayName(event),
			SenderID:  strconv.FormatInt(event.UserID, 10),
			Content:   strings.TrimSpace(text),
			MessageID: msgID,
			Time:      llm.FormatMessageTime(time.Now()),
			ImageKeys: retainEventImages(event, engine),
		},
		maxBufferSize,
		strconv.FormatInt(event.UserID, 10),
		onPromote,
		msgID,
	)
	return guard
}

func stageGroupCompactMessage(event model.OneBotEvent, engine *llm.Engine) *llm.StagedGroupCompactGuard {
	if engine == nil || event.GroupID <= 0 {
		return nil
	}
	segments := ParseMessageSegments(event.Message)
	visibleText := extractUserText(segments)
	return stageGroupCompactText(event, visibleText, engine)
}

func formatGroupSpeakerMessage(event model.OneBotEvent, text string) string {
	return fmt.Sprintf("[user] %s (%d): %s", senderDisplayName(event), event.UserID, strings.TrimSpace(text))
}

func formatGroupAssistantMessage(botName, text string) string {
	if botName == "" {
		botName = defaultBotName
	}
	return fmt.Sprintf("[assistant] %s: %s", botName, strings.TrimSpace(text))
}

func extractBotReplyText(replyText string) string {
	var toolOutput struct {
		Messages []tools.Msg `json:"messages"`
	}
	if err := json.Unmarshal([]byte(replyText), &toolOutput); err == nil && len(toolOutput.Messages) > 0 {
		var texts []string
		for _, m := range toolOutput.Messages {
			if m.Type == "plain" && strings.TrimSpace(m.Text) != "" {
				texts = append(texts, strings.TrimSpace(m.Text))
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, " ")
		}
		return ""
	}
	return strings.TrimSpace(replyText)
}

// wrapGroupReply 按 env 开关为群聊回复前置 reply 段（引用原消息）与 at 段。
// 顺序：reply → at → base；两个开关都关闭时返回 base 原样，方便无条件调用。
// 贴纸不进行回复与@包装；显式引用与显式@自动去重。
func wrapGroupReply(base []tools.OneBotSegment, event model.OneBotEvent, scopes ...*runtimescope.Scope) []tools.OneBotSegment {
	scope := runtimescope.First(scopes)
	enableReply := scope.Getenv("ENABLE_REPLY_IN_GROUP_MSG") == "true"
	enableAt := scope.Getenv("ENABLE_AT_IN_GROUP_MSG") == "true"
	return parity.WrapGroupReplyOneBot(base, int64(event.MessageID), event.UserID, enableReply, enableAt)
}

func (c *wsConnection) historyKey(event model.OneBotEvent) string {
	baseKey := historyKey(event)
	if c != nil && c.mock {
		key := fmt.Sprintf("mock:%s:%s", c.generation, baseKey)
		c.mockSessions.Store(key, struct{}{})
		return key
	}
	return baseKey
}

func historyKey(event model.OneBotEvent) string {
	if event.MessageType == "group" {
		return fmt.Sprintf("group:%d", event.GroupID)
	}
	return fmt.Sprintf("private:%d", event.UserID)
}

func oneBotRouteScope(event model.OneBotEvent) modelrouter.Scope {
	scope := modelrouter.Scope{Platform: "onebot"}
	if event.MessageType == "group" && event.GroupID != 0 {
		scope.GroupID = strconv.FormatInt(event.GroupID, 10)
	}
	return scope
}

// extractUserText 从消息段中提取纯文本内容
func extractUserText(segments []content.MessageSegment) string {
	var texts []string

	for _, seg := range segments {
		switch seg.Type {
		case "text":
			if text, ok := seg.Data["text"].(string); ok {
				texts = append(texts, text)
			}
		case "at":
			texts = append(texts, fmt.Sprintf("[@%v] ", seg.Data["qq"]))
		case "face":
			texts = append(texts, fmt.Sprintf("[表情:%v] ", seg.Data["id"]))
		case "image", "mface":
			texts = append(texts, "[图片] ")
		case "record", "audio", "voice":
			texts = append(texts, "[语音] ")
		case "video":
			texts = append(texts, "[视频] ")
		case "file":
			if name := inboundFileDisplayName(seg.Data); name != "" {
				texts = append(texts, fmt.Sprintf("[文件:%s] ", name))
			} else {
				texts = append(texts, "[文件] ")
			}
		case "forward", "node":
			// Use the containing message ID to open a forward. Its transport
			// ID and embedded node data are never part of dialogue text.
			texts = append(texts, "[forward] ")
		case "reply":
			texts = append(texts, fmt.Sprintf("[回复:%v] ", seg.Data["id"]))
		case "location":
			texts = append(texts, fmt.Sprintf("[位置:%v,%v %v] ", seg.Data["lat"], seg.Data["lon"], seg.Data["title"]))
		case "json", "xml", "share", "contact", "music":
			texts = append(texts, inboundCardText(seg))
		default:
			texts = append(texts, "[未知消息段] ")
		}
	}

	return strings.TrimSpace(strings.Join(texts, ""))
}

func validateQuoteMessages(conn *wsConnection, msgs []tools.Msg, sessionID string) error {
	if conn == nil {
		return fmt.Errorf("active websocket connection is nil")
	}
	for _, m := range msgs {
		if m.Type == "quote" {
			mid, ok := numericMessageID(m.MessageID)
			if !ok || !conn.messageSessionMatches(mid, sessionID) {
				return fmt.Errorf("quote message_id %q is not valid or not observed on the active connection generation for session %s", m.MessageID, sessionID)
			}
		}
	}
	return nil
}

// trimSessionHistory trims shared history after a turn. A temporary conversation
// never ran against it, so it must not trigger trimming or private compaction.
func trimSessionHistory(tempChat *llm.TempChat, engine *llm.Engine, session *llm.SessionContext, routes ...modelrouter.Scope) {
	if tempChat != nil {
		return
	}
	engine.TrimSession(session, routes...)
}
