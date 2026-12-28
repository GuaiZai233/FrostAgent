package instance

import (
	"fmt"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Definition factories must be side-effect free and return the same IDs even
// when there is no runtime. Only pluginlife may activate their handlers.
type pluginDefinitions func() []pluginlife.Definition

type builtinPluginRegistry struct {
	all, registered []pluginlife.Definition
	catalog         []llm.ToolExecutor
}

// The registry includes business owners even when the distribution omits the
// legacy engine. Offline data management uses the same factory without activation.
func builtinPlugins(host runtimeHost, quota *pluginquota.Manager, engine *llm.Engine) (builtinPluginRegistry, error) {
	version := buildinfo.DisplayVersion()
	store, err := pluginstorage.DefinitionWithQuota(host.db, host.instanceID, version, quota)
	if err != nil {
		return builtinPluginRegistry{}, err
	}
	resources, err := pluginresources.Definitions(host.db, host.dir, host.instanceID, version, quota)
	if err != nil {
		return builtinPluginRegistry{}, err
	}
	resources = append([]pluginlife.Definition{store}, resources...)

	var router *modelrouter.Manager
	if engine != nil {
		router = engine.ModelRouter
	}
	balance, query, tool := balancePlugins(version, host.config.Get, router, engine)
	var additional []pluginlife.Definition
	if host.additionalPlugins != nil {
		additional = host.additionalPlugins()
	}
	registry := builtinPluginRegistry{all: slices.Concat(resources, []pluginlife.Definition{balance, query}, additional)}
	if engine == nil {
		registry.registered = slices.Concat(resources, additional)
	} else {
		registry.registered = registry.all
		registry.catalog = []llm.ToolExecutor{tool}
	}
	return registry, nil
}

func nativeDefinitionIDs(defs []pluginlife.Definition) ([]string, error) {
	// A definition from any source must not claim a native owner's identity.
	occurrences := make(map[string]int, len(defs))
	for _, def := range defs {
		occurrences[def.ID]++
	}
	ids := make([]string, 0, len(defs))
	for _, def := range defs {
		if def.Source != pluginlife.Native {
			continue
		}
		if plugins.BackupRecordID(def.ID) || !storage.ValidModuleRecordID(def.ID) || occurrences[def.ID] > 1 {
			return nil, fmt.Errorf("invalid or reserved native plugin ID %q", def.ID)
		}
		ids = append(ids, def.ID)
	}
	return ids, nil
}

func (m *Manager) nativePluginIDs(i *managed) ([]string, error) {
	i.mu.RLock()
	rt := i.runtime
	i.mu.RUnlock()
	if rt != nil && rt.assembly != nil {
		return slices.Clone(rt.assembly.protectedIDs), nil
	}
	host := runtimeHost{db: m.db, dir: m.dir(i.id), instanceID: i.id, additionalPlugins: m.additionalPlugins}
	registry, err := builtinPlugins(host, nil, nil)
	if err != nil {
		return nil, err
	}
	return nativeDefinitionIDs(registry.all)
}
