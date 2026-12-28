package modelrouter

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
)

// EndpointCredential is a published provider's API key together with its base URL. Both come from the
// same published endpoint under one lock, so a key can never be paired with a base URL from another version.
type EndpointCredential = balancequery.ProviderCredential

// EndpointCredential resolves only a published provider's credential for backend use.
// The catalog and secret are read under the publication lock so drafts and
// concurrent credential changes cannot supply a mismatched reference.
func (m *Manager) EndpointCredential(endpointID string) (EndpointCredential, error) {
	return m.endpointCredential(context.Background(), endpointID)
}

func (m *Manager) endpointCredential(ctx context.Context, endpointID string) (EndpointCredential, error) {
	unavailable := errors.New("Provider 的 API Key 不可用")
	if m == nil {
		return EndpointCredential{}, unavailable
	}
	if m.db != nil {
		if err := lockSnapshot(ctx, m.db.ModelRouterMu.RLock, m.db.ModelRouterMu.TryRLock); err != nil {
			return EndpointCredential{}, err
		}
		defer m.db.ModelRouterMu.RUnlock()
		if err := lockSnapshot(ctx, m.mu.Lock, m.mu.TryLock); err != nil {
			return EndpointCredential{}, err
		}
		defer m.mu.Unlock()
		if err := m.loadSQLContext(ctx); err != nil {
			return EndpointCredential{}, unavailable
		}
	} else {
		if err := lockSnapshot(ctx, m.mu.RLock, m.mu.TryRLock); err != nil {
			return EndpointCredential{}, err
		}
		defer m.mu.RUnlock()
		if m.loadErr != nil {
			return EndpointCredential{}, unavailable
		}
	}
	for _, endpoint := range m.active.Endpoints {
		if endpoint.ID == endpointID && endpoint.Enabled {
			key, err := m.secrets.resolve(ctx, endpoint)
			if err != nil || key == "" {
				return EndpointCredential{}, unavailable
			}
			return EndpointCredential{APIKey: key, BaseURL: endpoint.BaseURL}, nil
		}
	}
	return EndpointCredential{}, unavailable
}

// EndpointAPIKey resolves only the key of a published provider.
func (m *Manager) EndpointAPIKey(endpointID string) (string, error) {
	credential, err := m.EndpointCredential(endpointID)
	if err != nil {
		return "", err
	}
	return credential.APIKey, nil
}
