package botstatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	"github.com/GuaiZai233/FrostAgent/internal/timesleep"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"sort"
	"strings"
	"sync"
	"time"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"

	"connectrpc.com/connect"
)

// Service implements frostagent.v1.BotStatusServiceHandler.
type Service struct {
	engine       *llm.Engine
	version      string
	wsListenAddr string
	settingsMu   sync.Mutex
	labels       func(context.Context) func(string) string
	references   balancequery.References
}

// New creates a new BotStatusService.
func New(engine *llm.Engine, version, wsListenAddr string) *Service {
	return &Service{
		engine:       engine,
		version:      version,
		wsListenAddr: defaultString(wsListenAddr, "127.0.0.1:11023"),
	}
}

// GetOverview returns bot status overview.
func (s *Service) GetOverview(
	ctx context.Context,
	req *connect.Request[v1.GetOverviewRequest],
) (*connect.Response[v1.GetOverviewResponse], error) {
	uptime := int64(0)
	if !s.engine.StartedAt.IsZero() {
		uptime = int64(time.Since(s.engine.StartedAt).Seconds())
	}

	status := v1.BotStatus_BOT_STATUS_RUNNING
	if s.engine.Scope != nil && s.engine.Context().Err() != nil {
		status = v1.BotStatus_BOT_STATUS_STOPPED
	}
	if s.engine.SessionManager == nil {
		status = v1.BotStatus_BOT_STATUS_INITIALIZING
	}

	activeSessions := int32(0)
	if s.engine.SessionManager != nil {
		activeSessions = int32(s.engine.SessionManager.CountVisible())
	}

	// Build tool list
	var toolInfos []*v1.ToolInfo
	for _, tool := range s.engine.ManagedTools() {
		if tool.SubagentOnly {
			tool.Description = "（仅子Agent使用）" + tool.Description
		}
		toolInfos = append(toolInfos, &v1.ToolInfo{
			Name:         tool.Name,
			Description:  tool.Description,
			Enabled:      s.engine.ToolEnabled(tool.Name),
			Available:    tool.Available,
			Configurable: tool.Name == balancequery.ToolName || tool.Name == qqextend.ToolName || tool.Name == timesleep.ToolName,
		})
	}
	// Show existing retired switches so the console can clear them. These are
	// recovery controls only and never enter the engine's model tool catalog.
	if s.engine.Scope != nil && s.engine.Config != nil {
		var disabled []string
		if json.Unmarshal([]byte(s.engine.Config.Get(llm.DisabledToolsKey)), &disabled) == nil {
			legacy := s.legacyToolSettings()
			for _, name := range disabled {
				if description, ok := legacy[name]; ok {
					toolInfos = append(toolInfos, &v1.ToolInfo{
						Name:        name,
						Description: "历史禁用项：启用可解除此限制，此卡片随后消失。实际调用仍通过合并后的路由入口。 " + description,
						Enabled:     false, Available: true,
					})
					delete(legacy, name)
				}
			}
		}
	}

	// Sort by name to ensure deterministic order, with a stable tiebreaker for robustness.
	sort.SliceStable(toolInfos, func(i, j int) bool {
		if toolInfos[i] == nil {
			return false
		}
		if toolInfos[j] == nil {
			return true
		}
		if toolInfos[i].Name == toolInfos[j].Name {
			return toolInfos[i].Description < toolInfos[j].Description
		}
		return toolInfos[i].Name < toolInfos[j].Name
	})

	currentModel, currentModelDisplayName := s.currentModelNames(ctx)
	resp := &v1.GetOverviewResponse{
		BotName:                 envOrDefault(s.engine, "BOT_NAME", "助手"),
		Version:                 s.version,
		UptimeSeconds:           uptime,
		TotalMessagesProcessed:  s.engine.TotalMessagesProcessed.Load(),
		ActiveSessions:          activeSessions,
		CurrentModel:            currentModel,
		CurrentModelDisplayName: currentModelDisplayName,
		Status:                  status,
		Tools:                   toolInfos,
		WsListenAddr:            s.wsListenAddr,
		TokenUsage:              s.tokenUsage(ctx),
		StorageUsage:            s.storageUsage(ctx),
	}

	return connect.NewResponse(resp), nil
}

func envOrDefault(engine *llm.Engine, key, fallback string) string {
	if engine == nil {
		return fallback
	}
	return defaultString(engine.Getenv(key), fallback)
}

func defaultString(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}

// WithCatalog connects the two existing, administrator-only catalog views.
// Current inference always follows the public model dependency instead.
func (s *Service) WithCatalog(labels func(context.Context) func(string) string, references balancequery.References) *Service {
	s.labels, s.references = labels, references
	return s
}

func (s *Service) publishedModelDisplayNames(ctx context.Context) func(string) string {
	if s.labels != nil {
		return s.labels(ctx)
	}
	return func(upstream string) string { return upstream }
}

func (s *Service) currentModelNames(ctx context.Context) (upstreamModel, displayName string) {
	if s.engine == nil || s.engine.Models == nil {
		return "未配置", ""
	}
	target, err := s.engine.Models.Snapshot(ctx).Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{})
	if err != nil {
		return "已禁用", ""
	}
	return target.UpstreamModel, target.DisplayNameOrUpstream()
}

// GetSessions merges active sessions with durable group summaries before
// sorting and pagination, so every group appears at most once.
func (s *Service) GetSessions(
	ctx context.Context,
	req *connect.Request[v1.GetSessionsRequest],
) (*connect.Response[v1.GetSessionsResponse], error) {
	if s.engine == nil {
		return connect.NewResponse(&v1.GetSessionsResponse{}), nil
	}

	pageSize := int(req.Msg.GetPagination().GetPageSize())
	pageToken := req.Msg.GetPagination().GetPageToken()

	// Parse offset from page token (simple int-as-string token)
	offset := 0
	if pageToken != "" {
		fmt.Sscanf(pageToken, "%d", &offset)
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if offset < 0 {
		offset = 0
	}

	type sessionView struct {
		info      *v1.SessionInfo
		createdAt time.Time
		updatedAt time.Time
	}
	viewsByID := make(map[string]sessionView)
	if s.engine.SessionManager != nil {
		sessions := s.engine.SessionManager.ListSessions(0, 0)
		for _, sess := range sessions {
			if sess.IsMock() {
				continue
			}
			platform := derivePlatform(sess.ConversationID)

			sess.Lock()
			msgCount := len(sess.History)
			createdAt := sess.CreatedAt
			updatedAt := sess.UpdatedAt
			sess.Unlock()
			groupName := sess.GroupName()
			summary := sess.GroupRunningSummary()
			if isPrivateSession(sess.ConversationID) {
				summary = sess.PrivateRunningSummary()
			} else if !llm.GroupCompactAllowed(s.engine.Getenv, sess.ConversationID) {
				summary = ""
			}
			if groupName == "" {
				groupName = s.engine.SessionManager.GetGroupName(sess.ConversationID)
			}
			viewsByID[sess.ConversationID] = sessionView{
				info: &v1.SessionInfo{
					SessionId:    sess.ConversationID,
					Platform:     platform,
					MessageCount: int32(msgCount),
					CreatedAt:    createdAt.Format(time.RFC3339),
					LastActive:   updatedAt.Format(time.RFC3339),
					GroupSummary: summary,
					GroupName:    groupName,
				},
				createdAt: createdAt,
				updatedAt: updatedAt,
			}
		}
	}

	if s.engine.GroupSummaryStore != nil {
		records, err := s.engine.GroupSummaryStore.List()
		if err != nil {
			s.engine.Log().Warn(logs.SYSTEM, fmt.Sprintf("读取持久化群聊总结失败: %v", err))
		} else {
			for _, record := range records {
				if s.engine.SessionManager != nil && s.engine.SessionManager.HasCheckpoint(record.SessionID) {
					continue
				}
				// Persisted summaries are subject to the same group compact whitelist as live ones.
				recordSummary := record.Summary
				if !llm.GroupCompactAllowed(s.engine.Getenv, record.SessionID) {
					recordSummary = ""
				}
				targetID := ""
				if _, ok := viewsByID[record.SessionID]; ok {
					targetID = record.SessionID
				} else {
					for _, alias := range memory.SessionKeyAliases(record.SessionID) {
						if _, ok := viewsByID[alias]; ok {
							targetID = alias
							break
						}
					}
				}
				if targetID != "" {
					existing := viewsByID[targetID]
					if existing.info.GroupSummary == "" {
						existing.info.GroupSummary = recordSummary
					}
					if existing.info.GroupName == "" && s.engine.SessionManager != nil {
						existing.info.GroupName = s.engine.SessionManager.GetGroupName(record.SessionID)
					}
					if record.CreatedAt.Before(existing.createdAt) {
						existing.createdAt = record.CreatedAt
						existing.info.CreatedAt = record.CreatedAt.Format(time.RFC3339)
					}
					if record.UpdatedAt.After(existing.updatedAt) {
						existing.updatedAt = record.UpdatedAt
						existing.info.LastActive = record.UpdatedAt.Format(time.RFC3339)
					}
					viewsByID[targetID] = existing
					continue
				}
				gName := ""
				if s.engine.SessionManager != nil {
					gName = s.engine.SessionManager.GetGroupName(record.SessionID)
				}
				viewsByID[record.SessionID] = sessionView{
					info: &v1.SessionInfo{
						SessionId:    record.SessionID,
						Platform:     derivePlatform(record.SessionID),
						CreatedAt:    record.CreatedAt.Format(time.RFC3339),
						LastActive:   record.UpdatedAt.Format(time.RFC3339),
						GroupSummary: recordSummary,
						GroupName:    gName,
					},
					createdAt: record.CreatedAt,
					updatedAt: record.UpdatedAt,
				}
			}
		}
	}

	// Group profiles retain observed names independently of live sessions and
	// compact summaries, including groups that never reached a compact batch.
	if s.engine.GroupManager != nil {
		groups, err := s.engine.GroupManager.ListGroups()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		for _, group := range groups {
			id := "group:" + group.GroupID
			if !memory.IsQQPlatform(group.Platform) {
				id = group.Platform + ":" + id
			}
			canonical := memory.CanonicalSessionKey(id)
			matched := false
			for key, view := range viewsByID {
				if memory.CanonicalSessionKey(key) != canonical {
					continue
				}
				if view.info.GroupName == "" {
					view.info.GroupName = group.GroupName
				}
				viewsByID[key] = view
				matched = true
				break
			}
			if !matched {
				viewsByID[id] = sessionView{info: &v1.SessionInfo{SessionId: id, Platform: derivePlatform(id), GroupName: group.GroupName,
					CreatedAt: group.UpdatedAt.Format(time.RFC3339), LastActive: group.UpdatedAt.Format(time.RFC3339)},
					createdAt: group.UpdatedAt, updatedAt: group.UpdatedAt}
			}
		}
	}
	if s.engine.ChatHistory != nil && s.engine.ChatHistory.Store != nil {
		scopes, err := s.engine.ChatHistory.Store.Scopes(ctx)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("session archive unavailable"))
		}
		for _, scope := range scopes {
			id := scope.Platform + ":" + scope.MessageType + ":" + scope.TargetID
			id = memory.CanonicalSessionKey(id)
			exists := false
			for _, alias := range memory.SessionKeyAliases(id) {
				if _, ok := viewsByID[alias]; ok {
					exists = true
					break
				}
			}
			if !exists {
				viewsByID[id] = sessionView{info: &v1.SessionInfo{SessionId: id, Platform: derivePlatform(id)}}
			}
		}
	}
	views := make([]sessionView, 0, len(viewsByID))
	for _, view := range viewsByID {
		if scope, ok := chatHistoryScope(view.info.SessionId); ok && s.mockArchiveScope(scope) {
			continue
		}
		if req.Msg.Platform != "" && !(strings.EqualFold(req.Msg.Platform, view.info.Platform) || memory.IsQQPlatform(req.Msg.Platform) && memory.IsQQPlatform(view.info.Platform)) {
			continue
		}
		views = append(views, view)
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].updatedAt.Equal(views[j].updatedAt) {
			return views[i].info.SessionId < views[j].info.SessionId
		}
		return views[i].updatedAt.After(views[j].updatedAt)
	})

	total := len(views)
	if offset > total {
		offset = total
	}
	end := offset + pageSize
	if end > total {
		end = total
	}
	sessionInfos := make([]*v1.SessionInfo, 0, end-offset)
	for _, view := range views[offset:end] {
		sessionInfos = append(sessionInfos, view.info)
	}
	nextOffset := offset + len(sessionInfos)
	nextToken := ""
	if nextOffset < total {
		nextToken = fmt.Sprintf("%d", nextOffset)
	}

	resp := &v1.GetSessionsResponse{
		Sessions: sessionInfos,
		Pagination: &v1.Pagination{
			PageSize:  int32(pageSize),
			PageToken: nextToken,
			Total:     int32(total),
		},
	}

	return connect.NewResponse(resp), nil
}

// GetSessionContext returns active messages, the latest compact batch, and a
// context preview for group and private sessions.
func (s *Service) GetSessionContext(
	ctx context.Context,
	req *connect.Request[v1.GetSessionContextRequest],
) (*connect.Response[v1.GetSessionContextResponse], error) {
	sessionID := strings.TrimSpace(req.Msg.GetSessionId())
	if sessionID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("session_id is required"))
	}

	limit := int(req.Msg.GetRecentLimit())
	if limit <= 0 {
		limit = 50
	}

	platform := derivePlatform(sessionID)
	resp := &v1.GetSessionContextResponse{
		SessionId: sessionID,
		Platform:  platform,
	}

	var runningSummary string
	var lastUserPrompt string
	var summaryGroups []llm.SummaryGroup
	var recentMessages []string
	var recentStructuredMessages []llm.GroupCompactMessage
	var historyMsgs []*v1.SessionHistoryMessageProto
	// Decided per session ID, independent of whether a live session exists, so the durable
	// fallback below cannot resurrect a summary for a non-whitelisted group.
	groupCompactDisabled := !llm.GroupCompactAllowed(s.engine.Getenv, sessionID)

	// Mock (Direct Chat) sessions are ephemeral debug state: never expose
	// their history or last prompt through the session inspector.
	if s.engine.SessionManager != nil {
		if sessCore, ok := s.engine.SessionManager.Get(sessionID); ok {
			if sess, isSess := sessCore.(*llm.SessionContext); isSess && !sess.IsMock() {
				if err := sess.RecoveryError(); err != nil {
					return nil, connect.NewError(connect.CodeUnavailable, err)
				}
				var snap llm.GroupContextSnapshot
				var history []llm.ChatMessage
				if isPrivateSession(sessionID) {
					snap, history = sess.SnapshotPrivateContext(limit)
				} else {
					snap = sess.SnapshotGroupContextForInspection(limit, 100000, "")
					history = sess.Snapshot()
					if groupCompactDisabled {
						snap = llm.WithoutCompactSummary(snap)
					}
				}
				runningSummary = snap.RunningSummary
				summaryGroups = snap.SummaryGroups
				recentMessages = snap.RecentMessages
				recentStructuredMessages = snap.RecentStructuredMessages

				lastSysPrompt, lastModel := sess.LastPromptTrace()
				resp.SystemPrompt = lastSysPrompt
				resp.Model = lastModel
				lastUserPrompt = sess.LastUserPrompt()
				actualRequest, requestAt := sess.LastActualRequest()
				resp.ActualRequestJson = actualRequest
				if !requestAt.IsZero() {
					resp.RequestAt = requestAt.Format(time.RFC3339Nano)
				}

				for _, h := range history {
					contentStr := llm.InspectionContent(h.Content)
					historyMsgs = append(historyMsgs, &v1.SessionHistoryMessageProto{
						Role:             h.Role,
						Content:          contentStr,
						ToolHistoryRunId: h.ToolHistoryRunID,
					})
				}
			}
		}
	}

	// Fallback to durable summary store if active summary is empty
	if isGroupSession(sessionID) && !groupCompactDisabled && runningSummary == "" && s.engine.GroupSummaryStore != nil && !s.engine.SessionManager.HasCheckpoint(sessionID) {
		if rec, ok, err := s.engine.GroupSummaryStore.Get(sessionID); err == nil && ok && rec.Summary != "" {
			runningSummary = rec.Summary
		}
	}

	resp.RunningSummary = runningSummary
	resp.RecentMessages = recentMessages
	resp.History = historyMsgs
	resp.GroupCompactDisabled = groupCompactDisabled

	for _, g := range summaryGroups {
		groupInfo := &v1.SummaryGroupInfoProto{
			Summary:        g.Summary,
			MessageIds:     g.MessageIDs,
			StartMessageId: g.StartMessageID,
			EndMessageId:   g.EndMessageID,
			StartIndex:     int32(g.StartIndex),
			EndIndex:       int32(g.EndIndex),
			Messages:       g.Messages,
		}
		for _, message := range g.StructuredMsgs {
			groupInfo.StructuredMessages = append(groupInfo.StructuredMessages, groupMessageToProto(message))
		}
		resp.SummaryGroups = append(resp.SummaryGroups, groupInfo)
	}
	for _, message := range recentStructuredMessages {
		resp.RecentStructuredMessages = append(resp.RecentStructuredMessages, groupMessageToProto(message))
	}
	if resp.Model != "" {
		resp.ModelDisplayName = s.publishedModelDisplayNames(ctx)(resp.Model)
	}

	if isPrivateSession(sessionID) {
		// Private compaction is injected into ordinary history, not group XML.
		// This is a context preview, not a reconstruction of the last LLM request.
		messages := make([]*v1.SessionHistoryMessageProto, 0, len(historyMsgs)+2)
		if resp.SystemPrompt != "" {
			messages = append(messages, &v1.SessionHistoryMessageProto{Role: "system", Content: resp.SystemPrompt})
		}
		messages = append(messages, historyMsgs...)
		if lastUserPrompt != "" {
			// The exact user-role segment of the latest request, including the
			// adapter's <response_context> guidance that durable history strips.
			messages = append(messages, &v1.SessionHistoryMessageProto{Role: "user", Content: "[最近一次实际请求的用户段]\n" + lastUserPrompt})
		}
		preview, _ := json.MarshalIndent(struct {
			Model    string                           `json:"model,omitempty"`
			Messages []*v1.SessionHistoryMessageProto `json:"messages"`
		}{Model: resp.Model, Messages: messages}, "", "  ")
		resp.PromptText = string(preview)
		if req.Msg.IncludePrompt != nil && !req.Msg.GetIncludePrompt() {
			resp.PromptText = ""
			resp.SystemPrompt = ""
			resp.ActualRequestJson = ""
		}
		return connect.NewResponse(resp), nil
	}

	// Construct session context preview with XML tags (reflecting actual prompt structure)
	var promptBuilder strings.Builder
	if runningSummary != "" {
		promptBuilder.WriteString("<group_running_summary>\n")
		promptBuilder.WriteString(runningSummary)
		promptBuilder.WriteString("\n</group_running_summary>\n\n")
	}
	if len(recentStructuredMessages) > 0 {
		promptBuilder.WriteString(llm.FormatRecentGroupMessagesContext(recentStructuredMessages))
		promptBuilder.WriteString("\n\n")
	}
	if lastUserPrompt != "" {
		promptBuilder.WriteString("[最近一次实际请求的用户段]\n")
		promptBuilder.WriteString(lastUserPrompt)
		promptBuilder.WriteString("\n\n")
	}
	promptBuilder.WriteString(fmt.Sprintf("<response_context>\n当前会话: %s\n平台: %s\n</response_context>", sessionID, platform))
	resp.PromptText = promptBuilder.String()

	if req.Msg.IncludePrompt != nil && !req.Msg.GetIncludePrompt() {
		resp.PromptText = ""
		resp.SystemPrompt = ""
		resp.ActualRequestJson = ""
	}
	return connect.NewResponse(resp), nil
}

func groupMessageToProto(message llm.GroupCompactMessage) *v1.GroupMessageInfoProto {
	return &v1.GroupMessageInfoProto{
		Role:             message.Role,
		Sender:           message.Sender,
		SenderId:         message.SenderID,
		Content:          message.Content,
		MessageId:        message.MessageID,
		Time:             message.Time,
		ToolHistoryRunId: message.ToolHistoryRunID,
		ImageHashes:      message.ImageKeys,
		ImageDescription: message.ImageDescription,
		MediaDescription: message.MediaDescription,
	}
}

// DeleteGroupSummary resets active compact state and removes its durable copy.
func (s *Service) DeleteGroupSummary(
	ctx context.Context,
	req *connect.Request[v1.DeleteGroupSummaryRequest],
) (*connect.Response[v1.DeleteGroupSummaryResponse], error) {
	sessionID := strings.TrimSpace(req.Msg.GetSessionId())
	if sessionID == "" || !isGroupSession(sessionID) {
		return connect.NewResponse(&v1.DeleteGroupSummaryResponse{
			Error: "a group session_id is required",
		}), nil
	}
	if s.engine.GroupSummaryStore == nil {
		return connect.NewResponse(&v1.DeleteGroupSummaryResponse{
			Error: "group summary store is unavailable",
		}), nil
	}

	if s.engine.SessionManager != nil {
		s.engine.SessionManager.ResetGroupCompact(sessionID)
	}
	if err := s.engine.GroupSummaryStore.Delete(sessionID); err != nil {
		return connect.NewResponse(&v1.DeleteGroupSummaryResponse{
			Error: err.Error(),
		}), nil
	}
	s.engine.Log().Info(logs.SYSTEM, "群聊总结已删除 ("+sessionID+")")
	return connect.NewResponse(&v1.DeleteGroupSummaryResponse{Success: true}), nil
}

func isGroupSession(sessionID string) bool {
	s := strings.ToLower(sessionID)
	return !isPrivateSession(s) && (strings.HasPrefix(s, "group:") || strings.Contains(s, ":group:"))
}

func isPrivateSession(sessionID string) bool {
	s := ":" + strings.ToLower(sessionID)
	privateIndex := strings.Index(s, ":private:")
	groupIndex := strings.Index(s, ":group:")
	// Only the first kind marker identifies the session; the rest is an opaque ID.
	return privateIndex >= 0 && (groupIndex < 0 || privateIndex < groupIndex)
}

// derivePlatform infers the platform from the session ID prefix.
func derivePlatform(sessionID string) string {
	s := strings.ToLower(sessionID)
	if strings.HasPrefix(s, "onebot:") || strings.HasPrefix(s, "qq:") {
		return "onebot"
	}
	// Native OneBot sessions predate platform-prefixed keys and use
	// group:<id> / private:<id>. Preserve their adapter identity so the web
	// inspector can filter them as OneBot sessions.
	if strings.HasPrefix(s, "group:") || strings.HasPrefix(s, "private:") {
		return "onebot"
	}
	if platform, _, ok := strings.Cut(s, ":"); ok {
		return platform
	}
	// 兼容已知使用下划线作为前缀分隔的历史/外部会话格式（如 discord_group_123）。
	// 针对已知平台前缀白名单匹配，避免将包含下划线的普通 ID（如 some_random_id）误判为平台名。
	for _, knownPrefix := range []string{"discord_", "telegram_", "onebot_"} {
		if strings.HasPrefix(s, knownPrefix) {
			return strings.TrimSuffix(knownPrefix, "_")
		}
	}
	return "unknown"
}

// storageUsage never fails the overview: any measurement problem is reported as
// an unavailable section so the rest of the page still renders.
func (s *Service) storageUsage(ctx context.Context) *v1.StorageUsageOverview {
	if s.engine.StorageUsage == nil {
		return nil
	}
	snapshot, err := s.engine.StorageUsage.Snapshot(ctx)
	if err != nil {
		return &v1.StorageUsageOverview{}
	}
	result := &v1.StorageUsageOverview{Available: true, TotalBytes: snapshot.Total}
	for _, item := range snapshot.Items {
		result.Items = append(result.Items, &v1.StorageUsageItem{Category: item.Category, Bytes: item.Bytes})
	}
	return result
}

func (s *Service) tokenUsage(ctx context.Context) *v1.TokenUsageOverview {
	if s.engine.TokenUsage == nil {
		return nil
	}
	snapshot, err := s.engine.TokenUsage.Snapshot(ctx)
	if err != nil {
		return &v1.TokenUsageOverview{Incomplete: true}
	}
	result := &v1.TokenUsageOverview{Available: true, Incomplete: snapshot.Incomplete}
	counter := func(c tokenusage.Counter) *v1.TokenUsageCounter {
		return &v1.TokenUsageCounter{Value: c.Value, UnestimatedRequests: c.UnestimatedRequests}
	}
	for _, row := range snapshot.Modules {
		result.Modules = append(result.Modules, &v1.TokenUsageModule{Module: row.Module, Requests: row.Requests,
			Input: counter(row.Input), Output: counter(row.Output), Total: counter(row.Total), Cached: counter(row.Cached), CacheHits: counter(row.CacheHits)})
	}
	return result
}
