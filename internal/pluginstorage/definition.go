package pluginstorage

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Definition builds the compiled builtin storage plugin. The host supplies the
// shared database handle and the instance identity; the plugin is native, so it
// can be disabled but pluginlife refuses to uninstall it.
func Definition(db *storage.DB, instanceID, version string) (pluginlife.Definition, error) {
	return DefinitionWithQuota(db, instanceID, version, nil)
}

// DefinitionWithQuota builds the builtin storage plugin with shared instance
// quota accounting.
func DefinitionWithQuota(db *storage.DB, instanceID, version string, quota *pluginquota.Manager) (pluginlife.Definition, error) {
	service, err := NewServiceWithQuota(db, instanceID, quota)
	if err != nil {
		return pluginlife.Definition{}, err
	}
	if version == "" {
		version = "builtin"
	}
	return pluginlife.Definition{
		ID: PluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{ServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return run.ProvideService(ServiceName, operationsFor(service))
		},
	}, nil
}
