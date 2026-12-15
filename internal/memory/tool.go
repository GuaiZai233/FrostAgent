package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// ToolDefinition returns a fresh schema for the native memory registration.
func ToolDefinition() core.Tool {
	return core.Tool{
		Name:        "memory",
		Description: "管理当前作用域的记忆。群聊写入始终属于当前群；搜索和列出可读取当前群及本轮发言者的用户记忆，不能读取其他用户或其他群。可以 write、search、list、reflect、set_member_name。警告：请谨慎使用list，除非用户明确要求！",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"description": "操作类型：write（写入）、search（搜索）、list（列出）、reflect（后台反思整理）、set_member_name（设置当前群成员优先称呼）",
					"enum":        []string{"write", "search", "list", "reflect", "set_member_name"},
				},
				"user_id": map[string]any{
					"type":        "string",
					"description": "set_member_name 时可选；目标成员的 QQ 号。不填则使用当前发言者的可信身份。只允许当前群已观察的成员。",
				},
				"scope": map[string]any{
					"type":        "string",
					"enum":        []string{"current", "user", "group"},
					"description": "仅用于 search/list：current（默认）搜索本轮可读范围；user 只读本轮发言者的用户记忆；group 只读当前群记忆。用户和群由后端可信身份确定，不能指定其他目标。write 始终写入当前会话作用域。",
				},
				"preferred_name": map[string]any{
					"type":        "string",
					"description": "set_member_name 时必填；新的优先称呼。传空字符串可清除优先称呼，恢复使用 QQ 昵称。不要仅依据群名片设定称呼。",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "写入的记忆内容（action=write 时必填）",
				},
				"source_media": map[string]any{
					"type":        "string",
					"enum":        []string{"text", "image", "media"},
					"description": "write 时的事实来源：从当前图片识别结果记住的内容使用 image；从当前语音/视频转述结果记住的内容使用 media；直接来自当前用户文字使用 text。图片与音视频转述内容不作为发送者原话。",
				},
				"evidence": map[string]any{
					"type":        "string",
					"description": "write 时可提供当前用户文字、图片识别结果或音视频转述结果中的原文片段。图文混合消息中，写入文字摘要时应提供文字原文作为 evidence。",
				},
				"query": map[string]any{"type": "string", "description": "搜索时的自然语言查询。与tags同时提供时优先使用query；未提供query时使用tags。"},
				"tags": map[string]any{
					"type":        "array",
					"description": "write 时写入标签，search 时搜索标签（如[\"maimai\",\"游戏版本\"]）。每个标签应是实体、主题、属性、版本名、别名或同义词，去掉\"当前、什么、帮我查\"等无检索价值的语气词，固定名称保持完整不要拆分。1～6个。",
					"items":       map[string]any{"type": "string", "minLength": 1},
					"minItems":    1,
					"maxItems":    6,
				},
			},
			"required": []string{"action"},
		},
	}
}

func textResult(content string) core.ToolExecutionResult {
	return core.ToolExecutionResult{Content: content}
}

// ExecuteTool accepts the authenticated turn separately from model arguments.
func (m *Module) ExecuteTool(ctx context.Context, run Turn, args string) (core.ToolExecutionResult, error) {
	var params struct {
		Query         string   `json:"query"`
		Scope         string   `json:"scope"`
		Action        string   `json:"action"`
		Content       string   `json:"content"`
		Tags          []string `json:"tags"`
		SourceMedia   string   `json:"source_media"`
		Evidence      string   `json:"evidence"`
		UserID        string   `json:"user_id"`
		PreferredName *string  `json:"preferred_name"`
	}
	if err := json.Unmarshal([]byte(args), &params); err != nil {
		return textResult(""), fmt.Errorf("参数解析失败: %w", err)
	}

	if run.Owner == "" {
		return textResult("无法获取当前用户信息"), nil
	}
	currentUser := run.Owner
	groupID := run.Route.GroupID

	switch params.Action {
	case "set_member_name":
		if groupID == "" {
			return textResult("只能在群聊中设置成员称呼"), nil
		}
		if run.Mock {
			return textResult("模拟会话模式下不能持久化成员称呼"), nil
		}
		if m.Groups == nil {
			return textResult("群记忆功能未启用"), nil
		}
		if params.PreferredName == nil {
			return textResult("设置成员称呼需要提供 preferred_name 参数"), nil
		}
		name := strings.TrimSpace(*params.PreferredName)
		if name != SanitizeProfileText(*params.PreferredName) {
			return textResult("成员称呼不能包含控制字符且不能超过 64 个字符"), nil
		}
		userID := strings.TrimSpace(params.UserID)
		if userID == "" {
			userID = run.ActorUserID
		}
		if userID == "" {
			return textResult("无法确定目标成员的 QQ 号"), nil
		}
		groupStore, err := m.Groups.GetGroupStoreForPlatform(run.Route.Platform, groupID)
		if err != nil {
			return textResult(m.Log().ReportError(logs.TOOL, "获取群成员档案失败", err, run.SessionID)), nil
		}
		updated, err := groupStore.SetObservedMemberPreferredName(userID, name, nil)
		if err != nil {
			return textResult(m.Log().ReportError(logs.TOOL, "设置成员称呼失败", err, run.SessionID)), nil
		}
		if !updated {
			return textResult("当前群尚未观察到该成员，无法设置称呼"), nil
		}
		if name == "" {
			return textResult("成员优先称呼已清除"), nil
		}
		return textResult("成员优先称呼已更新"), nil
	case "write":
		if run.Mock {
			return textResult("记忆已记录（模拟会话：断电即丢，不持久化保存）"), nil
		}
		if params.Content == "" {
			return textResult("写入记忆需要提供 content 参数"), nil
		}
		if groupID != "" {
			if m.Groups == nil {
				return textResult("群记忆功能未启用"), nil
			}
			groupStore, err := m.Groups.GetGroupStoreForPlatform(run.Route.Platform, groupID)
			if err != nil {
				return textResult(m.Log().ReportError(logs.TOOL, "获取群记忆存储失败", err, run.SessionID)), nil
			}
			entry := MemoryEntry{
				ID:              GenerateID(),
				Owner:           GroupOwnerExplicit,
				OwnerType:       OwnerGroup,
				ScopeType:       ScopeGroup,
				GroupID:         groupID,
				Content:         params.Content,
				Tags:            params.Tags,
				Source:          SourceManual,
				SourceMessageID: run.Source.MessageID,
				SourceSenderID:  run.ActorUserID,
				CreatedAt:       time.Now(),
				UpdatedAt:       time.Now(),
			}
			_, hasTextEvidence := ValidateEvidence(run.Source.Content, params.Evidence)
			isText := params.SourceMedia == "text" &&
				(hasTextEvidence || strings.Contains(run.Source.Content, params.Content))
			imageSource := run.Source.ImageDescription != ""
			mediaSource := run.Source.MediaDescription != ""
			if mediaSource && (params.SourceMedia == "media" || !imageSource) && !isText {
				entry.SourceMedia = SourceMediaMedia
				entry.Summary = SanitizeSummary(params.Content)
				entry.Evidence, _ = ValidateEvidence(run.Source.MediaDescription, params.Evidence)
				entry.SourceMessageID = run.Source.MessageID
				entry.SourceSenderID = run.ActorUserID
			} else if imageSource && !isText {
				entry.SourceMedia = SourceMediaImage
				entry.Summary = SanitizeSummary(params.Content)
				entry.Evidence, _ = ValidateEvidence(run.Source.ImageDescription, params.Evidence)
				entry.SourceMessageID = run.Source.MessageID
				entry.SourceSenderID = run.ActorUserID
			}
			if err := groupStore.Save(entry); err != nil {
				return textResult(m.Log().ReportError(logs.TOOL, "写入群记忆失败", err, run.SessionID)), nil
			}
			return core.ToolExecutionResult{Content: "群记忆已写入", MemoryWritten: true}, nil
		}
		if m.Writer == nil {
			return textResult("记忆写入功能未启用"), nil
		}
		if err := m.Writer.WriteByOwner(
			currentUser,
			run.OwnerType,
			params.Content,
			params.Tags,
		); err != nil {
			return textResult(m.Log().ReportError(logs.TOOL, "写入失败", err, run.SessionID)), nil
		}
		return core.ToolExecutionResult{Content: "记忆已写入", MemoryWritten: true}, nil

	case "search", "list":
		tags := cleanSearchTags(params.Tags)
		query := strings.TrimSpace(params.Query)
		if params.Action == "search" {
			if len(tags) == 0 && query == "" {
				return textResult("搜索需要提供 query 或 tags 参数（1～6个标签）"), nil
			}
			if query == "" && len(tags) > 6 {
				return textResult("搜索最多支持 6 个不同的 tags 标签"), nil
			}
		}
		if params.UserID != "" {
			return textResult("记忆读取身份由本轮发送者确定，user_id 仅用于 set_member_name"), nil
		}
		return m.readTool(ctx, run, params.Scope, query, tags, params.Action == "list")

	case "reflect":
		if groupID != "" {
			return textResult("群聊暂不支持记忆反思整理"), nil
		}
		if run.Mock {
			return textResult("模拟会话模式下禁用记忆反思重构"), nil
		}
		if m.Reflections == nil {
			return textResult("记忆反思功能未启用"), nil
		}
		status, started, err := m.Reflections.Start(currentUser)
		if err != nil {
			return textResult(m.Log().ReportError(logs.TOOL, "启动记忆反思失败", err, run.SessionID)), nil
		}
		if !started {
			target := status.Owner
			if target == "" {
				target = "全部用户"
			}
			return textResult(fmt.Sprintf("记忆反思任务正在运行（范围：%s）", target)), nil
		}
		return textResult("记忆反思任务已在后台启动，完成后会更新主题索引"), nil

	default:
		return textResult("未知操作，支持：write、search、list、reflect、set_member_name"), nil
	}
}

// cleanSearchTags trims whitespace, lowercases, deduplicates, and filters empty tags.
func cleanSearchTags(tags []string) []string {
	seen := make(map[string]bool, len(tags))
	result := make([]string, 0, len(tags))
	for _, t := range tags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if !seen[lower] {
			seen[lower] = true
			result = append(result, lower)
		}
	}
	return result
}

// readTool resolves a model-selected scope kind against trusted turn
// authority. It never accepts an arbitrary owner or conversation identifier.
func (m *Module) readTool(ctx context.Context, run Turn, requested, query string, tags []string, list bool) (core.ToolExecutionResult, error) {
	if requested != "" && requested != "current" && requested != "user" && requested != "group" {
		return textResult("scope 仅支持 current、user、group"), nil
	}
	var scopes []SearchScope
	for _, scope := range run.ReadScopes() {
		if requested == "user" && scope.Type != ScopePrivate || requested == "group" && scope.Type != ScopeGroup {
			continue
		}
		scopes = append(scopes, scope)
	}
	if len(scopes) == 0 {
		return textResult("当前轮次没有所请求作用域的读取权限"), nil
	}
	batches := make([][]MemoryEntry, 0, len(scopes))
	for _, scope := range scopes {
		var entries []MemoryEntry
		var err error
		if list {
			entries, err = m.ListScope(ctx, scope)
		} else {
			entries, err = m.SearchScope(ctx, scope, query, tags)
		}
		if err != nil {
			return textResult(m.Log().ReportError(logs.TOOL, "读取记忆失败", err, run.SessionID)), nil
		}
		batches = append(batches, entries)
	}
	// Give both authorized scopes room within the existing recall budget.
	var filtered []MemoryEntry
	for offset := 0; ; offset++ {
		added := false
		for _, entries := range batches {
			if offset < len(entries) {
				filtered = append(filtered, entries[offset])
				added = true
			}
		}
		if !added {
			break
		}
	}
	if m.Reader != nil {
		filtered = m.Reader.Limit(filtered)
	} else if len(filtered) > 20 {
		filtered = filtered[:20]
	}
	if len(filtered) == 0 {
		return textResult("未找到相关记忆"), nil
	}
	if !list && !run.Mock {
		for _, scope := range scopes {
			var recalled []MemoryEntry
			for _, entry := range filtered {
				if entry.ScopeType == scope.Type {
					recalled = append(recalled, entry)
				}
			}
			if err := m.RecordScopeRecall(scope, recalled); err != nil {
				m.Log().Warn(logs.SYSTEM, fmt.Sprintf("更新记忆召回次数失败: %v", err))
			}
		}
		now := time.Now()
		for i := range filtered {
			filtered[i].AccessCount++
			filtered[i].UpdatedAt = now
		}
	}
	result, _ := json.Marshal(filtered)
	return textResult(string(result)), nil
}
