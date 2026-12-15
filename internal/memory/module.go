package memory

import (
	"context"
	"fmt"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// Module owns one runtime generation's memory services. Concurrent turns
// share the stores but never retain each other's request identity here.
type Module struct {
	*runtimescope.Scope
	Reader      *Reader
	Writer      *Writer
	Gateway     *Gateway
	Catalog     *CatalogStore
	Groups      *GroupManager
	Reflections *ReflectionManager
	Embeddings  *Embeddings
}

// Turn is the host-authenticated view. It excludes the session, delivery
// hooks, model router and all capabilities of unrelated tools.
type Turn struct {
	SessionID, Owner           string
	OwnerType                  OwnerType
	ActorUserID, ActorPlatform string
	Route                      core.RouteContext
	Source                     GroupMessage
	Awareness, Mock, Temporary bool
	NoMemory, NoPersonality    bool
}

func (m *Module) RememberRoute(turn Turn) {
	if !turn.Temporary && turn.Owner != "" && m.Writer != nil {
		m.Writer.RememberRoute(turn.Owner, turn.Route)
	}
}

// ReadScopes binds memory access to the current conversation and its
// adapter-authenticated sender. Model arguments never select an owner or group.
func (r Turn) ReadScopes() []SearchScope {
	groupID := r.Route.GroupID
	if groupID == "" && strings.HasPrefix(r.Owner, "group:") {
		groupID = strings.TrimPrefix(r.Owner, "group:")
	}
	if groupID == "" {
		if r.OwnerType == OwnerGroup || strings.TrimSpace(r.Owner) == "" || r.Owner == "group:" {
			return nil
		}
		return []SearchScope{{Type: ScopePrivate, Owner: CanonicalOwner(r.Owner)}}
	}
	scopes := []SearchScope{{Type: ScopeGroup, Platform: r.Route.Platform, GroupID: groupID}}
	// Timer turns have no sending user. Quoted authors and mentioned users do
	// not grant access; only the identity supplied by the adapter can do so.
	if r.Awareness || strings.TrimSpace(r.ActorUserID) == "" || strings.TrimSpace(r.ActorPlatform) == "" {
		return scopes
	}
	if CanonicalPlatform(r.ActorPlatform) != CanonicalPlatform(r.Route.Platform) {
		return scopes
	}
	owner, _ := OwnerForPlatformPrivate(r.ActorPlatform, strings.TrimSpace(r.ActorUserID))
	return append(scopes, SearchScope{Type: ScopePrivate, Owner: owner})
}

// SearchScope searches one already-authorized scope. Scope filtering
// happens before callers apply a recall limit, including without Embedding.
func (m *Module) SearchScope(ctx context.Context, scope SearchScope, query string, tags []string) ([]MemoryEntry, error) {
	if m.Gateway == nil {
		return nil, fmt.Errorf("记忆功能未启用")
	}
	var entries []MemoryEntry
	var err error
	if m.Embeddings != nil {
		if query == "" {
			query = strings.Join(tags, ", ")
		}
		entries, err = m.Embeddings.Search(ctx, scope, query, 20)
	} else if scope.Type == ScopeGroup {
		if m.Groups == nil {
			return nil, fmt.Errorf("群记忆功能未启用")
		}
		group, openErr := m.Groups.GetGroupStoreForPlatform(scope.Platform, scope.GroupID)
		if openErr != nil {
			return nil, openErr
		}
		if query != "" || len(tags) == 0 {
			entries, err = group.Search(query, 0)
		} else {
			entries, err = group.SearchByTags(tags, 0)
		}
	} else {
		if m.Reader == nil || scope.Owner == "" {
			return nil, fmt.Errorf("无法读取用户记忆")
		}
		if query != "" || len(tags) == 0 {
			entries, err = m.Reader.Recall(ctx, query)
		} else {
			entries, err = m.Reader.SearchByTags(ctx, tags)
		}
	}
	if err != nil {
		return nil, err
	}
	if scope.Type == ScopeGroup {
		return m.Gateway.FilterGroup(entries), nil
	}
	entries = m.Gateway.FilterPrivate(entries, scope.Owner)
	for i := range entries {
		entries[i].ScopeType = ScopePrivate
		entries[i].GroupID = ""
	}
	return entries, nil
}

func (m *Module) ListScope(ctx context.Context, scope SearchScope) ([]MemoryEntry, error) {
	if scope.Type != ScopeGroup {
		if m.Reader == nil || m.Gateway == nil || scope.Owner == "" {
			return nil, fmt.Errorf("无法读取用户记忆")
		}
		entries, err := m.Reader.Recall(ctx, "")
		if err != nil {
			return nil, err
		}
		entries = m.Gateway.FilterPrivate(entries, scope.Owner)
		for i := range entries {
			entries[i].ScopeType = ScopePrivate
			entries[i].GroupID = ""
		}
		return entries, nil
	}
	if m.Groups == nil || m.Gateway == nil {
		return nil, fmt.Errorf("群记忆功能未启用")
	}
	group, err := m.Groups.GetGroupStoreForPlatform(scope.Platform, scope.GroupID)
	if err != nil {
		return nil, err
	}
	entries, err := group.ListAll()
	if err != nil {
		return nil, err
	}
	return m.Gateway.FilterGroup(entries), nil
}

func (m *Module) RecordScopeRecall(scope SearchScope, entries []MemoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if scope.Type != ScopeGroup {
		return m.Reader.RecordRecall(entries)
	}
	group, err := m.Groups.GetGroupStoreForPlatform(scope.Platform, scope.GroupID)
	if err != nil {
		return err
	}
	return group.RecordRecall(entries)
}
