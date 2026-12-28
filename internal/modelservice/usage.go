package modelservice

import (
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

// UsageModule applies the same local attribution before either provider sends
// a request. Media observations share the existing vision bucket.
func UsageModule(workload Workload, module string) (string, error) {
	if module == "" {
		module = string(workload)
	}
	if module == string(WorkloadMedia) {
		module = string(WorkloadVision)
	}
	if !slices.Contains(tokenusage.Modules, module) {
		return "", pluginlife.ErrOperation
	}
	return module, nil
}
