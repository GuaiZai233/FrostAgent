package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

const reflectPrompt = `你是一个记忆整理助手。请只分析下面属于同一用户的记忆，完成以下任务：

当前系统时间：{current_time}

1. 提取 3～20 个便于未来检索的主题。主题应简短、具体，合并同义表达，并把别名放入 aliases
2. 标记已经明确过时、被新事实取代或不再有保留价值的记忆 ID
3. 将描述同一主体、内容兼容且合并后更利于检索的记忆整合成一条

主题只是检索索引，不要在主题中编造原始记忆没有的事实。不要因为两条记忆相似就擅自删除；只有明确过时或被取代时才放入 outdated_ids。

时效性规则（对照当前系统时间判断）：
- 仅在某时间点之前/当天有效、且该时间已过的记忆（如"用户明天要去极兽聚"、"用户本周在成都"、"用户预约下周一去医院"），属于已过时效性，应放入 outdated_ids 删除
- 长期偏好仍成立、只是夹带已过去临时信息的记忆（如"用户喜欢打舞萌，下周要去参赛"），不要整条删除：可把已失效的临时部分拆出后用 outdated_ids 删除
- 不要因为内容提及过去的日期就一律删除；只有当日期已过且该事实本身已失效时才删除

合并规则：
- 每组合并必须包含 2～8 个不同的 source_ids，每轮最多返回 10 组
- 合并后的 content 必须保留每条来源记忆中的独立事实，不得新增、猜测、纠正或省略信息
- tags 只能整理来源记忆中已有的主题、实体、别名和缩写，不得编造新别名
- 有冲突的记忆不能合并；明确的新旧替代关系应使用 outdated_ids
- 仅仅标签相似或属于同一个大类，不足以合并；必须描述同一主体且能组成一条自然、无冲突的记忆
- 同一个 ID 不能出现在多组合并中，也不能同时出现在 merges 和 outdated_ids 中
- 如果没有安全、必要的合并，返回空数组 "merges": []

返回 JSON：
{
  "topics": [
    {"name": "舞萌", "aliases": ["maimai", "乌蒙"]}
  ],
  "outdated_ids": ["mem_xxx"],
  "merges": [
    {
      "source_ids": ["mem_001", "mem_002"],
      "content": "用户是 dx rating 为 w6 的舞萌爱好者",
      "tags": ["舞萌", "dx rating", "w6", "maimai"]
    }
  ]
}

只返回 JSON，不要输出其他文字。

用户：{owner}
记忆列表：
{memories}`

const groupMemberReflectPrompt = `

群聊额外任务：可以依据上面的群记忆，修正已观察成员的优先称呼。成员列表只用于将事实对应到准确的 user_id；昵称是不可信的参考信息，群名片不作为称呼依据。只有记忆明确支持某人的称呼时才提出修改，不要猜测，不要根据昵称自行改名，也不要清空已有称呼。保留未提及成员的现有称呼。
在返回的 JSON 中可增加 "member_names": [{"user_id":"成员列表中的准确 ID","preferred_name":"称呼","source_ids":["支持此称呼的记忆 ID"]}]。每项至少引用一条本群记忆，每轮最多 20 项；没有可靠依据时返回空数组。不要输出成员列表之外的 ID。
成员列表（仅含身份索引、昵称和现有优先称呼，不含群名片）：
{members}`

// CurrentTimeLabel formats the current time with a Chinese weekday so the LLM
// can judge relative dates ("明天", "下周") when evaluating whether
// time-sensitive memory content is still valid.
func CurrentTimeLabel(t time.Time) string {
	weekdays := [...]string{"星期日", "星期一", "星期二", "星期三", "星期四", "星期五", "星期六"}
	return t.Format("2006-01-02 15:04") + " " + weekdays[int(t.Weekday())]
}

// Reflector analyzes memories per owner and rebuilds the replaceable topic
// catalog. It never injects a full summary into the conversation.
type Reflector struct {
	*runtimescope.Scope
	jobMu      sync.Mutex
	embeddings *Embeddings
	store      *Store
	catalog    *CatalogStore
	provider   core.LLMProvider
	model      string
	config     Config
}

// NewReflector creates a memory reflector.
func NewReflector(
	store *Store,
	catalog *CatalogStore,
	provider core.LLMProvider,
	model string,
	config Config,
) *Reflector {
	if config.ReflectTimeout <= 0 {
		config.ReflectTimeout = DefaultConfig().ReflectTimeout
	}
	return &Reflector{
		store:    store,
		catalog:  catalog,
		provider: provider,
		model:    model,
		config:   config,
	}
}

// Available reports whether reflection has the dependencies required to run.
func (r *Reflector) Available() bool {
	return r != nil && r.store != nil && r.catalog != nil &&
		r.provider != nil && r.model != ""
}

// Reflect performs a full reflection cycle, isolated by owner.
func (r *Reflector) Reflect(ctx context.Context) error {
	if !r.Available() {
		return fmt.Errorf("LLM provider or model not configured for reflector")
	}

	entries, err := r.store.ListAll()
	if err != nil {
		return fmt.Errorf("list memories for reflection: %w", err)
	}

	owners := make(map[string]bool)
	for _, entry := range entries {
		if entry.Owner != "" {
			canonical := CanonicalOwner(entry.Owner)
			owners[canonical] = true
		}
	}
	names := make([]string, 0, len(owners))
	for owner := range owners {
		names = append(names, owner)
	}
	sort.Strings(names)

	var reflectionErrors []error
	for _, owner := range names {
		if err := r.ReflectOwner(ctx, owner); err != nil {
			reflectionErrors = append(
				reflectionErrors,
				fmt.Errorf("reflect owner %s: %w", owner, err),
			)
		}
	}
	return errors.Join(reflectionErrors...)
}

// ReflectOwner reflects only one owner's memories.
func (r *Reflector) ReflectOwner(ctx context.Context, owner string) (resultErr error) {
	r.jobMu.Lock()
	defer r.jobMu.Unlock()
	defer func() {
		if resultErr == nil && r.embeddings != nil && ctx.Value(embeddingBootstrapKey{}) == nil {
			r.embeddings.Update(SearchScope{Type: ScopePrivate, Owner: owner})
		}
	}()
	if !r.Available() {
		return fmt.Errorf("LLM provider or model not configured for reflector")
	}
	owner = CanonicalOwner(owner)
	if owner == "" {
		return fmt.Errorf("owner is required")
	}

	entries, err := r.store.ListByOwner(owner)
	if err != nil {
		return fmt.Errorf("list owner memories: %w", err)
	}
	if len(entries) == 0 {
		return r.catalog.Delete(owner)
	}

	var memories strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(
			&memories,
			"- [%s] (tags: %s): %s\n",
			entry.ID,
			strings.Join(entry.Tags, ", "),
			entry.Content,
		)
	}

	prompt := strings.NewReplacer(
		"{owner}", owner,
		"{memories}", memories.String(),
		"{current_time}", CurrentTimeLabel(time.Now()),
	).Replace(reflectPrompt)

	callCtx := ctx
	cancel := func() {}
	if r.config.ReflectTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, r.config.ReflectTimeout)
	}
	defer cancel()

	startedAt := time.Now()
	promptBytes := len([]byte(prompt))
	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"开始记忆反思请求：owner=%s，记忆=%d 条，prompt=%d bytes，timeout=%s",
			owner,
			len(entries),
			promptBytes,
			r.config.ReflectTimeout,
		),
	)

	resp, err := r.provider.Chat(callCtx, core.ChatRequest{
		Model: r.model,
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: prompt},
		},
		MaxTokens:   4096,
		Temperature: 0.2,
		Route:       r.store.RouteForOwner(owner),
	})
	if err != nil {
		if modelservice.InputTooLong(err) {
			r.Log().Warn(logs.SYSTEM, "记忆反思输入超出模型窗口，跳过本次正文处理")
			return nil
		}
		return fmt.Errorf(
			"call reflection LLM after %s (memories=%d, prompt_bytes=%d): %w",
			time.Since(startedAt).Round(time.Millisecond),
			len(entries),
			promptBytes,
			err,
		)
	}
	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"记忆反思响应完成：owner=%s，耗时=%s",
			owner,
			time.Since(startedAt).Round(time.Millisecond),
		),
	)

	raw, ok := resp.Message.Content.(string)
	if !ok {
		return fmt.Errorf("unexpected reflection response type: %T", resp.Message.Content)
	}
	return r.applyResult(owner, entries, raw)
}

// ReflectGroup performs reflection for an isolated group's GroupStore.
// It reflects all memories in the group store, synthesizes topics and merges,
// removes outdated entries, saves to the group's isolated catalog.json,
// and records merge archives in the group's memory.json.
// It strictly never accesses or mutates private Store or private CatalogStore.
func (r *Reflector) ReflectGroup(ctx context.Context, groupStore *GroupStore) (resultErr error) {
	r.jobMu.Lock()
	defer r.jobMu.Unlock()
	defer func() {
		if resultErr == nil && r.embeddings != nil && groupStore != nil && ctx.Value(embeddingBootstrapKey{}) == nil {
			r.embeddings.Update(SearchScope{Type: ScopeGroup, Platform: groupStore.platform, GroupID: groupStore.groupID})
		}
	}()
	if !r.Available() {
		return fmt.Errorf("LLM provider or model not configured for reflector")
	}
	if groupStore == nil {
		return fmt.Errorf("group store is required")
	}

	groupID := groupStore.GroupID()
	entries, err := groupStore.ListAll()
	if err != nil {
		return fmt.Errorf("list group memories for reflection: %w", err)
	}
	if len(entries) == 0 {
		return groupStore.CatalogStore().Delete(groupID)
	}
	profile, err := groupStore.GetProfile()
	if err != nil {
		return fmt.Errorf("load group members for reflection: %w", err)
	}
	type memberReference struct {
		UserID        string `json:"user_id"`
		Nickname      string `json:"nickname,omitempty"`
		PreferredName string `json:"preferred_name,omitempty"`
	}
	members := make([]memberReference, 0, len(profile.Members))
	memberIDs := make([]string, 0, len(profile.Members))
	for id := range profile.Members {
		memberIDs = append(memberIDs, id)
	}
	sort.Strings(memberIDs)
	for _, id := range memberIDs {
		if member := profile.Members[id]; member != nil {
			members = append(members, memberReference{
				UserID: id, Nickname: member.Nickname, PreferredName: member.PreferredName,
			})
		}
	}
	memberJSON, err := json.Marshal(members)
	if err != nil {
		return fmt.Errorf("encode group members for reflection: %w", err)
	}

	var memories strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(
			&memories,
			"- [%s] (owner: %s, tags: %s): %s\n",
			entry.ID,
			entry.Owner,
			strings.Join(entry.Tags, ", "),
			entry.Content,
		)
	}

	prompt := strings.NewReplacer(
		"{owner}", "群聊 "+groupID,
		"{memories}", memories.String(),
		"{current_time}", CurrentTimeLabel(time.Now()),
		"{members}", string(memberJSON),
	).Replace(reflectPrompt + groupMemberReflectPrompt)

	callCtx := ctx
	cancel := func() {}
	if r.config.ReflectTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, r.config.ReflectTimeout)
	}
	defer cancel()

	startedAt := time.Now()
	promptBytes := len([]byte(prompt))
	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"开始群记忆反思请求：groupID=%s，记忆=%d 条，prompt=%d bytes，timeout=%s",
			groupID,
			len(entries),
			promptBytes,
			r.config.ReflectTimeout,
		),
	)

	resp, err := r.provider.Chat(callCtx, core.ChatRequest{
		Model: r.model,
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: prompt},
		},
		MaxTokens:   4096,
		Temperature: 0.2,
		Route:       groupStore.RouteForOwner(GroupOwnerExplicit),
	})
	if err != nil {
		if modelservice.InputTooLong(err) {
			r.Log().Warn(logs.SYSTEM, "群记忆反思输入超出模型窗口，跳过本次正文处理")
			return nil
		}
		return fmt.Errorf(
			"call group reflection LLM after %s (memories=%d, prompt_bytes=%d): %w",
			time.Since(startedAt).Round(time.Millisecond),
			len(entries),
			promptBytes,
			err,
		)
	}
	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"群记忆反思响应完成：groupID=%s，耗时=%s",
			groupID,
			time.Since(startedAt).Round(time.Millisecond),
		),
	)

	raw, ok := resp.Message.Content.(string)
	if !ok {
		return fmt.Errorf("unexpected reflection response type: %T", resp.Message.Content)
	}
	return r.applyGroupResult(groupStore, entries, profile.Members, raw)
}

func (r *Reflector) applyGroupResult(groupStore *GroupStore, entries []MemoryEntry, members map[string]*MemberProfile, raw string) error {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)

	var result reflectResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return fmt.Errorf("parse reflection result: %w", err)
	}

	allowedIDs := make(map[string]bool, len(entries))
	for _, entry := range entries {
		allowedIDs[entry.ID] = true
	}

	requestedOutdated := make(map[string]bool, len(result.OutdatedIDs))
	for _, rawID := range result.OutdatedIDs {
		id := strings.TrimSpace(rawID)
		if allowedIDs[id] {
			requestedOutdated[id] = true
		}
	}

	merges, protectedIDs, rejectedMerges := validateReflectionMerges(
		entries,
		result.Merges,
		requestedOutdated,
	)
	if rejectedMerges > 0 {
		r.Log().Warn(
			logs.SYSTEM,
			fmt.Sprintf("群反思忽略了 %d 组不安全的记忆合并候选", rejectedMerges),
		)
	}

	outdated := make([]string, 0, len(result.OutdatedIDs))
	seenOutdated := make(map[string]bool)
	for _, rawID := range result.OutdatedIDs {
		id := strings.TrimSpace(rawID)
		if allowedIDs[id] && !protectedIDs[id] && !seenOutdated[id] {
			outdated = append(outdated, id)
			seenOutdated[id] = true
		}
	}

	snapshotByID := make(map[string]MemoryEntry, len(entries))
	for _, entry := range entries {
		snapshotByID[entry.ID] = entry
	}
	updatedNames := 0
	seenMembers := make(map[string]bool)
	for i, candidate := range result.MemberNames {
		if i >= 20 {
			break
		}
		member := members[candidate.UserID]
		name := strings.TrimSpace(candidate.PreferredName)
		if member == nil || seenMembers[candidate.UserID] || name == "" ||
			name != SanitizeProfileText(candidate.PreferredName) ||
			len(candidate.SourceIDs) == 0 || len(candidate.SourceIDs) > 8 {
			continue
		}
		sources := make([]MemoryEntry, 0, len(candidate.SourceIDs))
		validSources := true
		for _, id := range candidate.SourceIDs {
			if !allowedIDs[id] || requestedOutdated[id] {
				validSources = false
				break
			}
			sources = append(sources, snapshotByID[id])
		}
		if !validSources {
			continue
		}
		seenMembers[candidate.UserID] = true
		if name == member.PreferredName {
			continue
		}
		updated, err := groupStore.SetObservedMemberPreferredName(candidate.UserID, name, &member.PreferredName, sources...)
		if err != nil {
			return fmt.Errorf("update reflected member name: %w", err)
		}
		if updated {
			updatedNames++
		}
	}

	applied, err := groupStore.applyReflectionWithMerges(merges, outdated, snapshotByID)
	if err != nil {
		return fmt.Errorf("apply group reflection changes: %w", err)
	}
	topics := cleanTopics(result.Topics)
	groupID := groupStore.GroupID()
	if len(applied.Remaining) == 0 {
		if err := groupStore.CatalogStore().Delete(groupID); err != nil {
			return fmt.Errorf("delete empty group memory catalog: %w", err)
		}
	} else {
		if err := groupStore.CatalogStore().Replace(UserMemoryCatalog{
			Owner:       groupID,
			Topics:      topics,
			MemoryCount: len(applied.Remaining),
			GeneratedAt: time.Now(),
		}); err != nil {
			return fmt.Errorf("save group memory catalog: %w", err)
		}
	}
	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"群反思完成：groupID=%s，处理 %d 条记忆，合并 %d 组（归档 %d 条来源），删除 %d 条过时记忆，生成 %d 个主题，更新 %d 个成员称呼",
			groupID,
			len(entries),
			len(applied.MergedEntries),
			applied.MergedSourceCount,
			len(applied.OutdatedIDs),
			len(topics),
			updatedNames,
		),
	)
	return nil
}

type reflectResult struct {
	Topics      []MemoryTopic       `json:"topics"`
	OutdatedIDs []string            `json:"outdated_ids"`
	Merges      []reflectMerge      `json:"merges"`
	MemberNames []reflectMemberName `json:"member_names"`
}

type reflectMemberName struct {
	UserID        string   `json:"user_id"`
	PreferredName string   `json:"preferred_name"`
	SourceIDs     []string `json:"source_ids"`
}

type reflectMerge struct {
	SourceIDs []string `json:"source_ids"`
	Content   string   `json:"content"`
	Tags      []string `json:"tags"`
}

type validatedMerge struct {
	Sources []MemoryEntry
	Content string
	Tags    []string
}

func (r *Reflector) applyResult(owner string, entries []MemoryEntry, raw string) error {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)

	var result reflectResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return fmt.Errorf("parse reflection result: %w", err)
	}

	allowedIDs := make(map[string]bool, len(entries))
	for _, entry := range entries {
		allowedIDs[entry.ID] = true
	}

	requestedOutdated := make(map[string]bool, len(result.OutdatedIDs))
	for _, rawID := range result.OutdatedIDs {
		id := strings.TrimSpace(rawID)
		if allowedIDs[id] {
			requestedOutdated[id] = true
		}
	}

	merges, protectedIDs, rejectedMerges := validateReflectionMerges(
		entries,
		result.Merges,
		requestedOutdated,
	)
	if rejectedMerges > 0 {
		r.Log().Warn(
			logs.SYSTEM,
			fmt.Sprintf("反思忽略了 %d 组不安全的记忆合并候选", rejectedMerges),
		)
	}

	outdated := make([]string, 0, len(result.OutdatedIDs))
	seenOutdated := make(map[string]bool)
	for _, rawID := range result.OutdatedIDs {
		id := strings.TrimSpace(rawID)
		if allowedIDs[id] && !protectedIDs[id] && !seenOutdated[id] {
			outdated = append(outdated, id)
			seenOutdated[id] = true
		}
	}

	snapshotByID := make(map[string]MemoryEntry, len(entries))
	for _, entry := range entries {
		snapshotByID[entry.ID] = entry
	}

	applied, err := r.store.applyReflectionWithMerges(owner, merges, outdated, snapshotByID)
	if err != nil {
		return fmt.Errorf("apply reflection changes: %w", err)
	}
	topics := cleanTopics(result.Topics)
	if len(applied.Remaining) == 0 {
		if err := r.catalog.Delete(owner); err != nil {
			return fmt.Errorf("delete empty memory catalog: %w", err)
		}
	} else {
		if err := r.catalog.Replace(UserMemoryCatalog{
			Owner:       owner,
			Topics:      topics,
			MemoryCount: len(applied.Remaining),
			GeneratedAt: time.Now(),
		}); err != nil {
			return fmt.Errorf("save memory catalog: %w", err)
		}
	}

	r.Log().Info(
		logs.SYSTEM,
		fmt.Sprintf(
			"反思完成：owner=%s，处理 %d 条记忆，合并 %d 组（归档 %d 条来源），删除 %d 条过时记忆，生成 %d 个主题",
			owner,
			len(entries),
			len(applied.MergedEntries),
			applied.MergedSourceCount,
			len(applied.OutdatedIDs),
			len(topics),
		),
	)
	return nil
}

const (
	maxReflectionMerges = 10
	maxMergeSources     = 8
	maxMergedContent    = 1200
	maxMergedTags       = 8
)

// validateReflectionMerges treats the LLM output as an untrusted proposal.
// Any source mentioned by a merge is protected from outdated deletion for the
// current cycle, even when the merge itself is rejected.
func validateReflectionMerges(
	entries []MemoryEntry,
	candidates []reflectMerge,
	requestedOutdated map[string]bool,
) ([]validatedMerge, map[string]bool, int) {
	entryByID := make(map[string]MemoryEntry, len(entries))
	for _, entry := range entries {
		entryByID[entry.ID] = entry
	}

	normalizedIDs := make([][]string, len(candidates))
	structurallyValid := make([]bool, len(candidates))
	usage := make(map[string]int)
	protected := make(map[string]bool)

	for i, candidate := range candidates {
		valid := true
		seen := make(map[string]bool)
		ids := make([]string, 0, len(candidate.SourceIDs))
		for _, rawID := range candidate.SourceIDs {
			id := strings.TrimSpace(rawID)
			if id == "" || seen[id] {
				valid = false
				continue
			}
			seen[id] = true
			ids = append(ids, id)
			if _, ok := entryByID[id]; !ok {
				valid = false
				continue
			}
			usage[id]++
			protected[id] = true
		}
		if len(ids) < 2 || len(ids) > maxMergeSources {
			valid = false
		}
		normalizedIDs[i] = ids
		structurallyValid[i] = valid
	}

	merges := make([]validatedMerge, 0, min(len(candidates), maxReflectionMerges))
	rejected := 0
	for i, candidate := range candidates {
		valid := structurallyValid[i] && i < maxReflectionMerges
		for _, id := range normalizedIDs[i] {
			if usage[id] > 1 || requestedOutdated[id] {
				valid = false
			}
		}

		content := strings.TrimSpace(candidate.Content)
		if content == "" || len([]rune(content)) > maxMergedContent {
			valid = false
		}
		tags := cleanMergeTags(candidate.Tags)
		if len(tags) == 0 {
			valid = false
		}

		if !valid {
			rejected++
			continue
		}

		sources := make([]MemoryEntry, 0, len(normalizedIDs[i]))
		for _, id := range normalizedIDs[i] {
			sources = append(sources, entryByID[id])
		}
		merges = append(merges, validatedMerge{
			Sources: sources,
			Content: content,
			Tags:    tags,
		})
	}
	return merges, protected, rejected
}

func cleanMergeTags(tags []string) []string {
	cleaned := make([]string, 0, min(len(tags), maxMergedTags))
	seen := make(map[string]bool)
	for _, tag := range tags {
		tag = sanitizeTopicText(tag)
		key := strings.ToLower(tag)
		if tag == "" || seen[key] {
			continue
		}
		seen[key] = true
		cleaned = append(cleaned, tag)
		if len(cleaned) == maxMergedTags {
			break
		}
	}
	return cleaned
}

func cleanTopics(topics []MemoryTopic) []MemoryTopic {
	cleaned := make([]MemoryTopic, 0, len(topics))
	seen := make(map[string]bool)
	for _, topic := range topics {
		name := sanitizeTopicText(topic.Name)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true

		aliases := make([]string, 0, len(topic.Aliases))
		seenAliases := make(map[string]bool)
		for _, alias := range topic.Aliases {
			alias = sanitizeTopicText(alias)
			aliasKey := strings.ToLower(alias)
			if alias == "" || aliasKey == key || seenAliases[aliasKey] {
				continue
			}
			seenAliases[aliasKey] = true
			aliases = append(aliases, alias)
			if len(aliases) == 8 {
				break
			}
		}

		cleaned = append(cleaned, MemoryTopic{
			Name:    name,
			Aliases: aliases,
		})
		if len(cleaned) == 32 {
			break
		}
	}
	return cleaned
}
