package modelrouter

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// Administration publishes only the operator actions of this instance's
// official plugin. Configuration and drafts remain editable while it is off.
type Administration struct{ current atomic.Pointer[activeRouter] }
type activeRouter struct {
	run     *pluginlife.Run
	manager *Manager
}

func (a *Administration) bind(run *pluginlife.Run, manager *Manager) error {
	active := &activeRouter{run, manager}
	if err := run.Own(func() error { a.current.CompareAndSwap(active, nil); return nil }); err != nil {
		return err
	}
	return run.Stage(func(context.Context, *pluginlife.Run) error { a.current.Store(active); return nil }, nil)
}

// Each management action pins one run across both resolving the credential
// and the network operation. Never retry against a successor generation.
func withRouter[T any](ctx context.Context, a *Administration, fn func(context.Context, *Manager) (T, error)) (T, error) {
	var zero T
	if a == nil {
		return zero, pluginlife.ErrRetired
	}
	active := a.current.Load()
	if active == nil {
		return zero, pluginlife.ErrRetired
	}
	done, ok := active.run.Enter()
	if !ok {
		return zero, pluginlife.ErrRetired
	}
	defer done()
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(active.run.Context(), cancel)
	defer stop()
	if err := call.Err(); err != nil {
		return zero, err
	}
	if !active.run.Active() {
		return zero, pluginlife.ErrRetired
	}
	// Keep the read lock until this exact run owns cancellation and cleanup.
	runtimescope.ReleaseOperation(ctx)
	out, err := fn(call, active.manager)
	if !active.run.Active() {
		return zero, pluginlife.ErrRetired
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return out, err
}

func (m *Manager) ownsCatalog(other *Manager) bool {
	// The shared catalog owns the control-plane draft. A selected instance
	// may preview it, but never another instance's routes or another database.
	return m == other || (m.db != nil && other != nil && m.db == other.db &&
		(m.instanceID == other.instanceID || other.IsSharedCatalog()))
}

// Editor loads the control-plane catalog on first use. A preview must enter
// its provider run before even the first SQL or credential read. Concurrent
// callers can abandon their own read without waiting on another initializer.
type Editor func(context.Context) *Manager

func (p Plugin) Editor() Editor {
	var current atomic.Pointer[Manager]
	return func(ctx context.Context) *Manager {
		if m := current.Load(); m != nil {
			return m
		}
		m := newSQL(ctx, p.DB, p.InstanceID, p.Scope)
		if ctx.Err() != nil || current.CompareAndSwap(nil, m) {
			return m
		}
		return current.Load()
	}
}

func (m *Manager) previewEditor(ctx context.Context, editor Editor) (*Manager, error) {
	if editor == nil {
		return nil, pluginlife.ErrOperation
	}
	catalog := editor(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.ownsCatalog(catalog) {
		return nil, pluginlife.ErrOperation
	}
	return catalog, nil
}

func (a *Administration) List(ctx context.Context, editor Editor, endpointID, owner string) ([]UpstreamModelInfo, error) {
	return withRouter(ctx, a, func(call context.Context, m *Manager) ([]UpstreamModelInfo, error) {
		catalog, err := m.previewEditor(call, editor)
		if err != nil {
			return nil, err
		}
		return catalog.listUpstreamModels(call, endpointID, owner)
	})
}

func (a *Administration) Test(ctx context.Context, editor Editor, modelID, endpointID, owner string) (string, time.Duration, error) {
	type result struct {
		content  string
		duration time.Duration
	}
	out, err := withRouter(ctx, a, func(call context.Context, m *Manager) (result, error) {
		catalog, err := m.previewEditor(call, editor)
		if err != nil {
			return result{}, err
		}
		content, duration, err := catalog.testModel(call, modelID, endpointID, owner)
		return result{content, duration}, err
	})
	return out.content, out.duration, err
}

func (a *Administration) BalanceProviders(ctx context.Context) []balancequery.Provider {
	providers, _ := withRouter(ctx, a, func(call context.Context, m *Manager) ([]balancequery.Provider, error) {
		cfg, err := m.published(call)
		if err != nil {
			return nil, err
		}
		result := make([]balancequery.Provider, 0, len(cfg.Endpoints))
		for _, ep := range cfg.Endpoints {
			result = append(result, balancequery.Provider{ID: ep.ID, DisplayName: ep.DisplayName, BaseURL: ep.BaseURL, Available: ep.Enabled && ep.APIKeyConfigured})
		}
		return result, nil
	})
	return providers
}

func (a *Administration) BalanceRequest(ctx context.Context, cfg balancequery.Config, execute bool) (string, error) {
	return withRouter(ctx, a, func(call context.Context, m *Manager) (string, error) {
		return balancequery.RequestWithProvider(call, cfg, execute, m.endpointCredential)
	})
}

// Published labels are historical metadata, independent of the active model
// provider. The projection reads no endpoint configuration or credentials.
func (p Plugin) HistoryLabels(ctx context.Context) func(string) string {
	names, _ := (&Manager{db: p.DB}).PublishedModelDisplayNames(ctx)
	return names.Resolve
}
