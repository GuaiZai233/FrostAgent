package instance

import (
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

// Construct definitions only. Offline data management must be able to identify
// protected owners without starting a runtime or activating any plugin.
func builtinPlugins(host runtimeHost, quota *pluginquota.Manager, engine *llm.Engine) ([]pluginlife.Definition, []llm.ToolExecutor, error) {
	version := buildinfo.DisplayVersion()
	store, err := pluginstorage.DefinitionWithQuota(host.db, host.instanceID, version, quota)
	if err != nil {
		return nil, nil, err
	}
	resources, err := pluginresources.Definitions(host.db, host.dir, host.instanceID, version, quota)
	if err != nil {
		return nil, nil, err
	}
	var router *modelrouter.Manager
	if engine != nil {
		router = engine.ModelRouter
	}
	balance, query, tool := balancePlugins(version, host.config.Get, router, engine)
	defs := append([]pluginlife.Definition{store}, resources...)
	return append(defs, balance, query), []llm.ToolExecutor{tool}, nil
}

func nativeDefinitionIDs(defs []pluginlife.Definition) []string {
	ids := make([]string, 0, len(defs))
	for _, def := range defs {
		if def.Source == pluginlife.Native {
			ids = append(ids, def.ID)
		}
	}
	return ids
}

func (m *Manager) nativePluginIDs(i *managed) ([]string, error) {
	i.mu.RLock()
	rt := i.runtime
	i.mu.RUnlock()
	if rt != nil && rt.assembly != nil {
		return slices.Clone(rt.assembly.nativeIDs), nil
	}
	host := runtimeHost{db: m.db, dir: m.dir(i.id), instanceID: i.id}
	defs, _, err := builtinPlugins(host, nil, nil)
	if err != nil {
		return nil, err
	}
	return nativeDefinitionIDs(defs), nil
}
