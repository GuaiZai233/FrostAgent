package llm

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
)

// MemoryPolicy is the native turn boundary. Session locks, cancellation and
// durable-session failure handling stay with the host.
type MemoryPolicy interface {
	RememberRoute(memory.Turn)
	Recall(context.Context, memory.Turn, string) (string, error)
	BatchLimits() (minTurns, maxTurns int)
	ExtractBatch(context.Context, []memory.PendingExtractionItem, func() bool) error
}

func (r RunContext) MemoryTurn() memory.Turn {
	t := memory.Turn{SessionID: r.SessionID, Owner: r.Owner, OwnerType: r.OwnerType,
		ActorUserID: r.ActorUserID, ActorPlatform: r.ActorPlatform, Source: r.MemorySource,
		Route:     core.RouteContext{Platform: r.RouteScope.Platform, GroupID: r.RouteScope.GroupID},
		Awareness: r.Awareness, Mock: r.Mock}
	if r.TempChat != nil {
		t.Temporary, t.NoMemory, t.NoPersonality = true, r.TempChat.NoMemory, r.TempChat.NoPersonality
	}
	return t
}

// LegacyMemory adapts direct Engine literals without caching request state.
// P3 binds its module before the Engine is published.
func (e *Engine) LegacyMemory() *memory.Module {
	if native, ok := e.MemoryPolicy.(*memory.Module); ok {
		return native
	}
	return &memory.Module{Scope: e.Scope, Reader: e.MemoryReader, Writer: e.MemoryWriter,
		Groups: e.GroupManager, Gateway: e.MemoryGateway, Catalog: e.MemoryCatalog,
		Reflections: e.MemoryReflections, Embeddings: e.MemoryEmbeddings}
}

func (e *Engine) memoryPolicy() MemoryPolicy {
	if e.MemoryPolicy != nil {
		return e.MemoryPolicy
	}
	return e.LegacyMemory()
}

func (r RunContext) MemoryReadScopes() []memory.SearchScope { return r.MemoryTurn().ReadScopes() }

func (e *Engine) SearchMemoryScope(ctx context.Context, scope memory.SearchScope, query string, tags []string) ([]memory.MemoryEntry, error) {
	return e.LegacyMemory().SearchScope(ctx, scope, query, tags)
}

func (e *Engine) ListMemoryScope(ctx context.Context, scope memory.SearchScope) ([]memory.MemoryEntry, error) {
	return e.LegacyMemory().ListScope(ctx, scope)
}

func (e *Engine) RecordMemoryScopeRecall(scope memory.SearchScope, entries []memory.MemoryEntry) error {
	return e.LegacyMemory().RecordScopeRecall(scope, entries)
}
