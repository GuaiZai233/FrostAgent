package modelrouter

import (
	"context"
	"strings"
)

// ModelDisplayNames maps recorded upstream names to labels in one published
// catalog view. An empty value marks an ambiguous or unlabeled entry.
type ModelDisplayNames map[string]string

// Resolve falls back to the upstream name when there is no unique label.
func (names ModelDisplayNames) Resolve(upstream string) string {
	if label := names[upstream]; label != "" {
		return label
	}
	return upstream
}

func (names ModelDisplayNames) add(upstream, label string) {
	if upstream == "" {
		return
	}
	// Historical rows have no endpoint identity. Disabled models still count:
	// one of them may be the model that actually produced the reply.
	if _, exists := names[upstream]; exists {
		label = ""
	}
	names[upstream] = label
}

// PublishedModelDisplayNames reads only model metadata, never endpoint
// credentials, routing bindings or drafts. The SQL catalog is published in a
// transaction, so a single query is coherent without taking the router locks.
func (m *Manager) PublishedModelDisplayNames(ctx context.Context) (ModelDisplayNames, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.db != nil {
		rows, err := m.db.SQL.QueryContext(ctx, `SELECT upstream_model, display_name FROM provider_models`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		names := make(ModelDisplayNames)
		for rows.Next() {
			var upstream, label string
			if err := rows.Scan(&upstream, &label); err != nil {
				return nil, err
			}
			// Match the normalization used when loading the full SQL catalog.
			names.add(strings.TrimSpace(upstream), strings.TrimSpace(label))
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return names, nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names := make(ModelDisplayNames, len(m.active.Models))
	for _, model := range m.active.Models {
		names.add(model.UpstreamModel, model.DisplayName)
	}
	return names, nil
}
