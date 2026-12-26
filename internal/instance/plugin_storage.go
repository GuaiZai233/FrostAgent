package instance

import (
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

// initPluginStorage registers the compiled builtin storage provider and the
// three Phase 3B resource builtins on the instance lifecycle. The host supplies
// the shared database, instance directory and instance ID; every builtin is
// native, so it may be disabled but never uninstalled. The shared quota manager
// is the trusted host configuration/usage seam for Phase 3C.
func initPluginStorage(d RuntimeDependencies) (RuntimeContribution, error) {
	quota, err := pluginquota.NewManager(d.db, d.dir, d.instanceID)
	if err != nil {
		return RuntimeContribution{}, err
	}
	storageDefinition, err := pluginstorage.DefinitionWithQuota(d.db, d.instanceID, d.engine.Version, quota)
	if err != nil {
		return RuntimeContribution{}, err
	}
	resourceDefinitions, err := pluginresources.Definitions(d.db, d.dir, d.instanceID, d.engine.Version, quota)
	if err != nil {
		return RuntimeContribution{}, err
	}
	plugins := make([]pluginlife.Definition, 0, 1+len(resourceDefinitions))
	plugins = append(plugins, storageDefinition)
	plugins = append(plugins, resourceDefinitions...)
	return RuntimeContribution{
		plugins:  plugins,
		services: runtimeServices{quotas: quota},
	}, nil
}
