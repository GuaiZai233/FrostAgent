package modelrouter

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

const PluginID = "model-router"

// Plugin is the compiled provider. Enumerating definitions and starting with
// the plugin disabled must not open its catalog or resolve any credentials.
type Plugin struct {
	DB             *storage.DB
	InstanceID     string
	Scope          *runtimescope.Scope
	Usage          *tokenusage.Store
	Administration *Administration
	ManagementOnly bool
}

func (p Plugin) Definition(version string) pluginlife.Definition {
	return pluginlife.Definition{
		ID: PluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{modelservice.Name, balancequery.ReferenceService},
		Activate: func(ctx context.Context, run *pluginlife.Run) error {
			if p.DB == nil || p.InstanceID == "" {
				return errors.New("model router requires an instance")
			}
			manager := newSQL(ctx, p.DB, p.InstanceID, p.Scope)
			manager.enableRuntimeFallback(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := manager.LoadError(); err != nil {
				if !p.ManagementOnly {
					return err
				}
				manager.Log().Error(logs.SYSTEM, "模型路由配置不可用，已进入未配置状态: "+err.Error())
			}
			manager.SetUsageStore(p.Usage)
			return manager.Provide(run, p.Administration)
		},
	}
}

// Provide registers this catalog on a model provider run. The session never
// leaves the provider; consumers use the same lifecycle checks for every call.
func (m *Manager) Provide(run *pluginlife.Run, admin *Administration) error {
	if err := balancequery.ProvideReferences(run, m.endpointCredential); err != nil {
		return err
	}
	if admin != nil {
		if err := admin.bind(run, m); err != nil {
			return err
		}
	}
	return modelservice.Provide(run, func(ctx context.Context) (modelservice.Session, error) {
		snapshot := m.snapshot(ctx)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if snapshot.LoadError() != nil {
			return nil, modelservice.ErrStorage
		}
		return session{m, snapshot}, nil
	})
}

type session struct {
	manager  *Manager
	snapshot *Snapshot
}

func (s session) CatalogRevision() int64 { return s.snapshot.CatalogRevision() }

func (t Target) streaming() bool {
	switch api.Format(t.APIFormat) {
	case api.Legacy, api.ChatCompletions, api.Custom:
		return t.HasCapability("stream")
	}
	return false
}

func (s session) Resolve(_ context.Context, workload Workload, scope Scope) (modelservice.Target, error) {
	mode, err := s.snapshot.BindingMode(workload, scope)
	if err != nil {
		return modelservice.Target{}, err
	}
	t, err := s.snapshot.Resolve(workload, scope)
	if err != nil {
		return modelservice.Target{Mode: mode}, err
	}
	result := modelservice.Target{
		Mode: mode, ModelID: t.ModelID, ModelDisplayName: t.ModelDisplayName, UpstreamModel: t.UpstreamModel,
		MaxInputTokens: t.MaxInputTokens, Capabilities: t.Capabilities,
	}
	if workload == WorkloadEmbedding {
		result.EmbeddingFingerprint = EmbeddingFingerprint(t)
	} else {
		result.InlineMedia = api.Format(t.APIFormat).SupportsInlineMedia()
		result.Streaming = t.streaming()
	}
	return result, nil
}

func (s session) Embed(ctx context.Context, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	target, client, err := s.embeddingSession(Scope(req.Route))
	if err != nil {
		return nil, err
	}
	req.Model = target.UpstreamModel
	return client.Embed(ctx, req)
}
