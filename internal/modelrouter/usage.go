package modelrouter

import (
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

// SetUsageStore is called before any runtime background workers are started.
func (m *Manager) SetUsageStore(store *tokenusage.Store) {
	m.usage.Store(store)
}

func (m *Manager) usageObserver(module string) func(*core.Usage) {
	// Requests with a pinned snapshot must not wait for another caller's
	// catalog read. Recording a completed request still uses its own budget.
	store := m.usage.Load()
	if store == nil {
		return nil
	}
	return func(usage *core.Usage) {
		if err := store.Record(module, usage); err != nil {
			m.Log().Error(logs.SYSTEM, "Token 用量保存失败，统计可能不完整: "+err.Error())
		}
	}
}
