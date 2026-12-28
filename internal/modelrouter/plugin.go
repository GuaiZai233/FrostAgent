package modelrouter

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/core"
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
	DB         *storage.DB
	InstanceID string
	Scope      *runtimescope.Scope
	Usage      *tokenusage.Store
}

func (p Plugin) Definition(version string) pluginlife.Definition {
	return pluginlife.Definition{
		ID: PluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{modelservice.Name},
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
				return err
			}
			manager.SetUsageStore(p.Usage)
			return modelservice.Provide(run, func(ctx context.Context) (modelservice.Session, error) {
				snapshot := manager.snapshot(ctx)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if snapshot.LoadError() != nil {
					return nil, modelservice.ErrStorage
				}
				return session{manager, snapshot}, nil
			})
		},
	}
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
	target, client, err := s.manager.EmbeddingSession(s.manager.WithSnapshot(ctx, s.snapshot), Scope(req.Route))
	if err != nil {
		return nil, err
	}
	req.Model = target.UpstreamModel
	return client.Embed(ctx, req)
}
