package memory

import (
	"context"
	"fmt"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// Recall builds the dynamic suffix with independent per-scope budgets. A
// storage failure must discard the entire suffix, not just the failing scope.
func (m *Module) Recall(ctx context.Context, turn Turn, query string) (string, error) {
	if turn.NoMemory {
		return "", nil
	}
	var prompt strings.Builder
	groupTurn := turn.Route.GroupID != "" || turn.OwnerType == OwnerGroup || strings.HasPrefix(turn.Owner, "group:")
	if !groupTurn {
		if turn.Owner != "" {
			if err := m.appendUserContext(ctx, &prompt, turn, turn.Owner, query, false); err != nil {
				return "", err
			}
		}
		return prompt.String(), nil
	}
	for _, scope := range turn.ReadScopes() {
		if scope.Type == ScopeGroup {
			if err := m.appendGroupContext(ctx, &prompt, turn, scope, query); err != nil {
				return "", err
			}
		} else if m.Reader != nil && m.Gateway != nil {
			if err := m.appendUserContext(ctx, &prompt, turn, scope.Owner, query, true); err != nil {
				return "", err
			}
		}
	}
	return prompt.String(), nil
}

func appendSection(prompt *strings.Builder, text string) {
	if text != "" {
		prompt.WriteString("\n\n")
		prompt.WriteString(text)
	}
}

func (m *Module) appendGroupContext(ctx context.Context, prompt *strings.Builder, turn Turn, scope SearchScope, query string) error {
	if m.Groups == nil {
		return nil
	}
	group, err := m.Groups.GetGroupStoreForPlatform(scope.Platform, scope.GroupID)
	if err != nil {
		return fmt.Errorf("open group memory: %w", err)
	}
	if group == nil {
		return nil
	}
	profile, err := group.GetProfile()
	if err != nil {
		return fmt.Errorf("read group profile: %w", err)
	}
	var sender *MemberProfile
	if profile != nil {
		sender = profile.GetMember(turn.ActorUserID)
		appendSection(prompt, MemberContextPrompt(sender))
	}
	if catalog := group.CatalogStore(); catalog != nil && !turn.NoPersonality {
		text, err := catalog.FormatForGroupPrompt(scope.GroupID)
		if err != nil {
			return fmt.Errorf("read group memory catalog: %w", err)
		}
		appendSection(prompt, text)
	}
	if m.Gateway == nil {
		return nil
	}
	var entries []MemoryEntry
	if m.Embeddings != nil {
		entries, err = m.Embeddings.Search(ctx, scope, query, 20)
		if err != nil {
			m.Log().Warn(logs.SYSTEM, fmt.Sprintf("群记忆向量召回失败，继续对话: %v", err))
			return nil
		}
	} else {
		entries, err = group.Search(query, 0)
		if err != nil {
			return fmt.Errorf("search group memory: %w", err)
		}
	}
	entries = m.Gateway.FilterGroup(entries)
	if len(entries) == 0 {
		return nil
	}
	entries = entries[:min(len(entries), 20)]
	appendSection(prompt, m.Gateway.FormatForGroupContext(entries, scope.GroupID, turn.ActorUserID, sender))
	if !turn.Mock && !turn.Temporary {
		if err := group.RecordRecall(entries); err != nil {
			return fmt.Errorf("record group memory recall: %w", err)
		}
	}
	return nil
}

// A sender's private facts in a group use a separate evidence container and
// never enter the group's catalog or recall accounting.
func (m *Module) appendUserContext(ctx context.Context, prompt *strings.Builder, turn Turn, owner, query string, inGroup bool) error {
	label, warning := "", "记忆向量召回失败，继续对话"
	if inGroup {
		label, warning = "sender ", "发言者用户记忆向量召回失败，继续对话"
	}
	if m.Catalog != nil && !turn.NoPersonality {
		text, err := m.Catalog.FormatForPrompt(owner)
		if err != nil {
			return fmt.Errorf("read %smemory catalog: %w", label, err)
		}
		appendSection(prompt, text)
	}
	if m.Reader == nil || m.Gateway == nil {
		return nil
	}
	scope := SearchScope{Type: ScopePrivate, Owner: owner}
	entries, err := m.SearchScope(ctx, scope, query, nil)
	if err != nil {
		if m.Embeddings != nil {
			m.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s: %v", warning, err))
			return nil
		}
		return fmt.Errorf("recall %smemory: %w", label, err)
	}
	entries = m.Reader.Limit(entries)
	if len(entries) == 0 {
		return nil
	}
	if inGroup {
		appendSection(prompt, m.Gateway.FormatForGroupUserContext(entries, owner))
	} else {
		appendSection(prompt, m.Gateway.FormatForPrivateContext(entries, owner))
	}
	if !turn.Mock && !turn.Temporary {
		if err := m.RecordScopeRecall(scope, entries); err != nil {
			return fmt.Errorf("record %smemory recall: %w", label, err)
		}
	}
	return nil
}
