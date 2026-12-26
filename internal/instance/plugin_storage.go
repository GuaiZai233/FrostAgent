package instance

import (
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

// initPluginStorage registers the compiled builtin storage provider on the
// instance lifecycle. The host supplies the shared database and instance ID;
// the provider is native, so it may be disabled but never uninstalled.
func initPluginStorage(d RuntimeDependencies) (RuntimeContribution, error) {
	definition, err := pluginstorage.Definition(d.db, d.instanceID, d.engine.Version)
	if err != nil {
		return RuntimeContribution{}, err
	}
	return RuntimeContribution{plugins: []pluginlife.Definition{definition}}, nil
}
