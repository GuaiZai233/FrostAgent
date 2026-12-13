package llm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func (r *dialogueRun) prepare(ctx context.Context, i int) (agent.Request, agent.Control) {
	e := r.engine
	if abort := r.validateIteration(ctx); abort.Decision != agent.Continue {
		return agent.Request{}, abort
	}
	// Backend-owned wait for "reply to bot + only @bot". It runs on the first pass only,
	// after every validity guard above, so an interrupted or stale turn never waits or records it.
	if i == 0 && r.hasRunCtx && r.runCtx.ReplyToBotMentionOnly {
		var abort *AgentRunResult
		r.forcedSleepGuidance, abort = r.runForcedMentionSleep(ctx)
		if abort != nil {
			if abort.Silent {
				return agent.Request{}, agent.Canceled()
			}
			return agent.Request{}, agent.Control{Decision: agent.Failure, Error: abort.Error}
		}
		// Like a model-issued time_sleep: messages that arrived during the wait are refreshed.
		r.refreshPromptPending = r.forcedSleepGuidance != ""
	}
	promptRefreshed := r.refreshPromptPending && r.runCtx.RefreshPrompt != nil
	if promptRefreshed {
		refreshed, err := r.runCtx.RefreshPrompt(ctx)
		if err != nil {
			return agent.Request{}, agent.Control{Decision: agent.Failure, Content: e.Log().ReportError(logs.SYSTEM, "挂起后上下文刷新失败", err, r.runCtx.SessionID), Error: err}
		}
		r.messages = replaceCurrentPrompt(r.messages, refreshed.Content)
		mergeSecurityNotice(&r.runCtx, refreshed.SecurityNotice)
	}
	r.refreshPromptPending = false
	if i == 0 || promptRefreshed {
		r.toolActivity = e.toolActivityBlock(ctx, r.runCtx)
	}
	if i == 0 && r.forcedSleepGuidance != "" {
		if abort := r.validateIteration(ctx); abort.Decision != agent.Continue {
			return agent.Request{}, abort
		}
	}
	e.TotalMessagesProcessed.Add(1)
	iterationSummary := fmt.Sprintf("【第%d轮思考开始】", i+1)
	e.Log().InfoWithConsoleSummary(logs.SYSTEM, iterationSummary, iterationSummary)

	r.messages = frostAgentSystemMessages(r.messages)
	// 每一轮刷新当前有效工具集合（包含运行时热开关的 MCP 工具）
	if e.Skills != nil {
		skillMessages, skillErr := e.skillMessages(ctx, r.messages)
		if skillErr != nil {
			return agent.Request{}, agent.Control{Decision: agent.Failure, Error: skillErr, Content: e.Log().ReportError(logs.SYSTEM, "技能上下文读取失败", skillErr, r.runCtx.SessionID)}
		}
		r.messages = skillMessages
	}
	r.messages = e.messageGuidanceMessagesFor(r.messages, !(r.hasRunCtx && (r.runCtx.Proactive || r.runCtx.Awareness)))
	compactArchivedToolMessages(r.messages)
	// Attach trusted metadata only to the provider request and its trace.
	requestMessages := withToolActivity(r.messages, r.toolActivity)
	if r.forcedSleepGuidance != "" {
		requestMessages = slices.Insert(requestMessages, 1, ChatMessage{Role: "system", Content: r.forcedSleepGuidance})
	}
	r.tracePrompt(ctx, requestMessages)
	request, modelTools := e.dialogueTools(ctx, e.requestRegistry())
	toolCtx := request.ctx
	if r.hasRunCtx && r.runCtx.Proactive && !r.runCtx.Awareness && TurnHasTool(toolCtx, "inspect_message_image") {
		requestMessages = slices.Insert(requestMessages, 1, ChatMessage{Role: "system", Content: WrapRuntimeGuidance(proactive.ImageInspectionGuidance)})
	}

	// Build transient constraints from current availability so a disabled
	// tool cannot leave an impossible instruction in later model requests.
	coreMsgs := convertToCoreMessages(requestMessages)
	if len(r.runCtx.DialogueAttachments) > 0 {
		for j, message := range requestMessages {
			if message.dialogueAttachmentOrigin {
				if prompt, ok := message.Content.(string); ok {
					coreMsgs[j].Content = append([]core.ContentPart{{Type: string(core.ContentPartTypeText), Text: prompt}}, r.runCtx.DialogueAttachments...)
				}
				break
			}
		}
	}
	coreMsgs = r.withStickerGuidance(coreMsgs)
	if r.hasRunCtx && r.runCtx.SecurityNotice != "" {
		noticeMsg := core.ChatMessage{
			Role:    core.RoleSystem,
			Content: r.runCtx.SecurityNotice,
		}
		if len(coreMsgs) > 0 && coreMsgs[0].Role == core.RoleSystem {
			coreMsgs = append([]core.ChatMessage{coreMsgs[0], noticeMsg}, coreMsgs[1:]...)
		} else {
			coreMsgs = append([]core.ChatMessage{noticeMsg}, coreMsgs...)
		}
	}

	chatReq := core.ChatRequest{
		Model:     r.modelName,
		Messages:  coreMsgs,
		Tools:     modelTools,
		MaxTokens: e.BillingConfig.MaxOutputTokens,
		Route: core.RouteContext{
			Platform: r.runCtx.RouteScope.Platform,
			GroupID:  r.runCtx.RouteScope.GroupID,
		},
		TraceID: r.runCtx.SessionID,
	}
	return agent.Request{Chat: chatReq, Tools: dialogueDispatcher{run: r, request: request}}, agent.Control{}
}

func (r *dialogueRun) tracePrompt(ctx context.Context, requestMessages []ChatMessage) {
	e := r.engine
	if sess := e.promptTraceSession(ctx); sess != nil && !(r.hasRunCtx && (r.runCtx.Mock || r.runCtx.TempChat != nil)) {
		var system []string
		for _, message := range requestMessages {
			if message.Role == "system" {
				if content, ok := message.Content.(string); ok {
					system = append(system, content)
				}
			}
		}
		sess.SetLastPromptTrace(strings.Join(system, "\n\n"), r.modelName)
		var lastUser string
		for _, message := range requestMessages {
			if message.Role == "user" {
				// Overwrite on every user turn so an unrecognised content type
				// cannot leave the previous request's text behind.
				lastUser = userContentText(message.Content)
			}
		}
		var traceEpoch uint64
		if r.hasRunCtx {
			traceEpoch = r.runCtx.Epoch
		}
		sess.SetLastUserPromptAtEpoch(traceEpoch, lastUser)
	}
}

func (r *dialogueRun) withStickerGuidance(coreMsgs []core.ChatMessage) []core.ChatMessage {
	e := r.engine
	if r.enforceStickerActivity() {
		if notice := e.stickerActivityPrompt(); notice != "" {
			for j := len(coreMsgs) - 1; j >= 0; j-- {
				if coreMsgs[j].Role == core.RoleUser {
					switch content := coreMsgs[j].Content.(type) {
					case string:
						coreMsgs[j].Content = notice + "\n\n" + content
					case []core.ContentPart:
						parts := append([]core.ContentPart(nil), content...)
						textIndex := -1
						for k, part := range parts {
							if part.Type == string(core.ContentPartTypeText) {
								textIndex = k
								break
							}
						}
						if textIndex >= 0 {
							parts[textIndex].Text = notice + "\n\n" + parts[textIndex].Text
						} else {
							parts = append([]core.ContentPart{{Type: string(core.ContentPartTypeText), Text: notice}}, parts...)
						}
						coreMsgs[j].Content = parts
					}
					break
				}
			}
		}
		if interval, remaining, grace := e.stickerActivitySnapshot(); interval == 0 || grace > 0 || remaining == interval {
			r.stickerEnforcing = false
			r.stickerAttempts = 0
		} else if remaining == 0 {
			r.stickerEnforcing = true
		}
		if r.stickerEnforcing {
			coreMsgs = append(coreMsgs, core.ChatMessage{Role: core.RoleUser, Content: stickerEnforcementPrompt})
		}
	} else {
		r.stickerEnforcing = false
		r.stickerAttempts = 0
	}
	return coreMsgs
}

func (r *dialogueRun) enforceStickerActivity() bool {
	return r.hasRunCtx && !r.runCtx.Mock && !r.runCtx.Proactive && r.engine.stickerToolAvailable()
}

func (r *dialogueRun) beginResponse() {
	e := r.engine
	clear(r.startedTools)
	if r.stickerEnforcing {
		if interval, remaining, grace := e.stickerActivitySnapshot(); !r.enforceStickerActivity() || interval == 0 || grace > 0 || remaining == interval {
			r.stickerEnforcing = false
			r.stickerAttempts = 0
		}
	}
}

func (r *dialogueRun) reviewReply(ctx context.Context, i int, contentStr string) agent.Control {
	r.beginResponse()
	e := r.engine
	outputBlocked := false
	if blocked, decision := e.securityEvaluate(r.runCtx, security.StageModelOutput, security.SourceModelOutput, contentStr, ""); blocked || decision.Action == security.WatchdogFilter {
		if decision.IsFailure {
			contentStr = security.ReportRejection(e.Log(), "安全审查失败：服务暂时不可用，模型输出已拦截", decision, r.runCtx.SessionID)
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出因安全审查服务异常被拦截: eval_id=%s", decision.EvaluationID))
			outputBlocked = true
		} else if decision.Action == security.WatchdogFilter && decision.SanitizedContent != "" {
			contentStr = decision.SanitizedContent
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制过滤脱敏: category=%s eval_id=%s", decision.Classification.Category, decision.EvaluationID))
		} else {
			contentStr = security.ReportRejection(e.Log(), "安全审查拦截：模型输出已拦截", decision, r.runCtx.SessionID)
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("模型输出被安全控制拦截: reason=%s eval_id=%s", decision.Reason, decision.EvaluationID))
			outputBlocked = true
		}
	}
	if r.hasRunCtx && r.runCtx.Proactive {
		contentStr, _ = filterStickerMessages(contentStr)
		comparisonText, comparable := contentStr, true
		if r.runCtx.FinalReplyText != nil {
			comparisonText, comparable = r.runCtx.FinalReplyText(contentStr)
		}
		if !outputBlocked && comparable && r.specificReplyEchoes.IsDuplicate(comparisonText) {
			// Keep the successful tool delivery as the public answer. Both
			// adapters already finalize tool-only replies without resending.
			contentStr = ""
		}
	}
	r.messages[len(r.messages)-1].Content = contentStr
	if runCanceled(ctx) {
		r.messages = r.messages[:len(r.messages)-1]
		return agent.Canceled()
	}
	if isStandaloneAssistantSilentMarker(contentStr) {
		if r.stickerEnforcing && r.enforceStickerActivity() {
			// Treat an internal silence marker like any other missed enforcement attempt.
			contentStr = ""
		} else {
			e.Log().WarnWithConsoleSummary(logs.SYSTEM, "模型以纯文本返回内部静默标记，已按保持沉默处理", "模型以纯文本返回内部静默标记，已按保持沉默处理")
			return agent.Control{Decision: agent.Silent, Reason: "provider_fallback"}
		}
	}
	finalSticker := r.hasRunCtx && r.runCtx.AdapterID == "onebot" && hasStickerImage(contentStr)
	willSendFinalMessage := contentStr != "" || (r.hasRunCtx && r.runCtx.Billing != nil && r.runCtx.Billing.BillingActive)
	if r.enforceStickerActivity() && !outputBlocked {
		if strings.TrimSpace(contentStr) == ignoreEnforceStickerMarker && (r.stickerEnforcing || e.stickerNeededBeforeReply()) {
			r.messages = r.messages[:len(r.messages)-1]
			r.forgiveSticker(i)
			return agent.Control{}
		}
		if !finalSticker && (r.stickerEnforcing || (willSendFinalMessage && e.stickerNeededBeforeReply())) {
			r.stickerEnforcing = true
			r.stickerAttempts++
			if r.stickerAttempts >= 3 {
				r.messages = r.messages[:len(r.messages)-1]
				r.forgiveSticker(i)
			}
			return agent.Control{}
		}
	}
	e.Log().InfoWithConsoleSummary(logs.SYSTEM, "【智能体给出最终答案】", "【智能体给出最终答案】")
	return agent.Control{Decision: agent.Finish, Content: contentStr, OutputBlocked: outputBlocked}
}

func (r *dialogueRun) afterBatch(i int, conflict string) bool {
	e := r.engine
	if conflict != "" {
		e.Log().WarnWithConsoleSummary(logs.TOOL, conflict, "工具调用冲突")
		if r.stickerEnforcing && r.enforceStickerActivity() {
			r.stickerAttempts++
			if r.stickerAttempts >= 3 {
				r.forgiveSticker(i)
			}
			return true
		}
		return false
	}
	if r.enforceStickerActivity() && (r.stickerEnforcing || e.stickerNeededBeforeReply()) {
		if interval, remaining, grace := e.stickerActivitySnapshot(); interval > 0 && grace == 0 && (remaining == 0 || r.stickerEnforcing) {
			if remaining == interval {
				// A sticker was sent in this batch; the quota is satisfied.
				r.stickerEnforcing = false
				r.stickerAttempts = 0
			} else if grace == 0 {
				r.stickerEnforcing = true
				r.stickerAttempts++
				if r.stickerAttempts >= 3 {
					r.forgiveSticker(i)
				}
				return true
			}
		}
	}
	return false
}

func (r *dialogueRun) forgiveSticker(i int) {
	r.messages = appendStickerForgiveness(r.messages, i)
	r.engine.grantStickerGrace()
	r.stickerEnforcing = false
	r.stickerAttempts = 0
}
