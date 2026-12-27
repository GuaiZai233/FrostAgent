package instance

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	memsvc "github.com/GuaiZai233/FrostAgent/internal/service/memory"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

type runtimeMemory struct {
	*memory.Module
	compactor *llm.GroupCompactor
	summaries *groupsummary.Store
	sessions  *llm.SessionManager
}

func newRuntimeMemory(d *runtimeBuild, routerManager *modelrouter.Manager) (*runtimeMemory, error) {
	db, instanceID, scope, dir := d.db, d.instanceID, d.Scope, d.dir
	memoryProvider := routerManager.Provider(modelrouter.WorkloadMemoryExtract, false, 120*time.Second)
	memoryConfig := memory.DefaultConfig()
	memoryConfig.ReflectTimeout = durationFromEnv(scope,
		"MEMORY_REFLECTION_TIMEOUT",
		memoryConfig.ReflectTimeout,
	)
	reflectionProvider := routerManager.Provider(modelrouter.WorkloadReflection, false, memoryConfig.ReflectTimeout)
	store := memory.NewSQLStore(db, instanceID)
	groupManager := memory.NewSQLGroupManager(db, instanceID, scope)
	reader := memory.NewReader(store, 20)
	writer := memory.NewWriter(store)
	writer.Scope = scope
	writer.SetGroupManager(groupManager)
	writer.SetLLM(memoryProvider, "model-router-memory-extract")
	groupSummaryStore, err := groupsummary.NewSQLStore(db, instanceID)
	if err != nil {
		return nil, err
	}
	sessionManager := llm.NewInactiveSessionManager(scope)
	sessionManager.SetGroupSummaryStore(groupSummaryStore)
	checkpoints := sessionstate.New(db, instanceID, filepath.Join(dir, "session-checkpoints"),
		func(message string) { scope.Log().Warn(logs.SYSTEM, message) })
	if err := sessionManager.EnablePersistence(checkpoints); err != nil {
		scope.Log().Warn(logs.SYSTEM, "会话快照恢复不完整，已恢复可读取的记录；请检查存储状态")
	}
	groupCompactBufferSize := positiveIntFromEnv(scope, "GROUP_COMPACT_BUFFER_SIZE", 20)
	groupCompactMaxBufferSize := positiveIntFromEnv(scope, "GROUP_COMPACT_MAX_BUFFER_SIZE", 0)
	groupCompactMinInterval := durationFromEnv(scope, "GROUP_COMPACT_MIN_INTERVAL", 30*time.Second)
	groupCompactor := llm.NewGroupCompactor(
		routerManager.Provider(modelrouter.WorkloadGroupCompact, false, 120*time.Second),
		groupSummaryStore,
		"model-router-group-compact",
		groupCompactBufferSize,
		groupCompactMinInterval,
	)
	groupCompactor.Scope = scope
	groupCompactor.SetGroupManager(groupManager)
	d.onClose("memory", groupCompactor.StopTimers)

	if groupCompactMaxBufferSize > 0 {
		if groupCompactMaxBufferSize < groupCompactBufferSize {
			scope.Log().Warn(
				logs.SYSTEM,
				fmt.Sprintf(
					"GROUP_COMPACT_MAX_BUFFER_SIZE (%d) < GROUP_COMPACT_BUFFER_SIZE (%d)，已自动修正为 %d 以确保压缩能正常触发",
					groupCompactMaxBufferSize,
					groupCompactBufferSize,
					groupCompactBufferSize,
				),
			)
		}
		groupCompactor.SetMaxBufferSize(groupCompactMaxBufferSize)
	}
	// Gateway: conversation scope filtering
	gateway := memory.NewGateway()
	// Reflection: background, owner-isolated topic catalog generation
	catalog := memory.NewSQLCatalogStore(db, instanceID, memory.ScopePrivate, "", "")
	reflector := memory.NewReflector(
		store,
		catalog,
		reflectionProvider,
		"model-router-reflection",
		memoryConfig,
	)
	reflectionSummary := fmt.Sprintf("✓ 记忆反思独立超时: %s", memoryConfig.ReflectTimeout)
	scope.Log().InfoWithConsoleSummary(
		logs.SYSTEM,
		reflectionSummary,
		reflectionSummary,
	)
	reflector.Scope = scope
	reflections := memory.NewReflectionManager(reflector)
	reflections.Scope = scope

	module := &memory.Module{
		Scope: scope, Reader: reader, Writer: writer, Gateway: gateway,
		Catalog: catalog, Reflections: reflections, Groups: groupManager,
	}
	groupCompactor.SetMemoryModule(module)
	if strings.EqualFold(scope.Getenv("ENABLE_EMBEDDING"), "true") {
		embeddings, err := memory.NewEmbeddings(scope, store, groupManager, routerManager, reflector)
		if err != nil {
			return nil, err
		}
		module.Embeddings = embeddings
		embeddings.BindWriter(writer)
	}
	compactSummary := fmt.Sprintf(
		"✓ 群聊 running compact 已启用 (buffer: %d, min interval: %s)",
		groupCompactBufferSize,
		groupCompactMinInterval,
	)
	scope.Log().InfoWithConsoleSummary(logs.SYSTEM, compactSummary, compactSummary)
	result := &runtimeMemory{Module: module, compactor: groupCompactor, summaries: groupSummaryStore, sessions: sessionManager}
	d.tools = append(d.tools, tools.NativeMemoryTool(module))
	memoryService := memsvc.New(store, groupManager, reflections)
	memoryService.SetEmbeddings(module.Embeddings)
	d.handle(pbconnect.NewMemoryServiceHandler(memoryService))
	return result, nil
}
