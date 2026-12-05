package backup

import (
	"fmt"
	"maps"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func normalizeSettingAliases(scope string, values map[string]string) (map[string]string, error) {
	aliases, err := storage.LegacySettingAliases(scope)
	if err != nil {
		return nil, err
	}
	result := maps.Clone(values)
	for _, from := range slices.Sorted(maps.Keys(aliases)) {
		old, exists := result[from]
		if !exists {
			continue
		}
		to := aliases[from]
		current := result[to]
		if current != "" && old != "" && current != old {
			return nil, fmt.Errorf("%s settings %s and %s have conflicting values", scope, from, to)
		}
		// An empty redacted slot must not hide a non-empty legacy value from
		// the import's ordinary secret handling.
		if current == "" {
			result[to] = old
		}
		delete(result, from)
	}
	return result, nil
}
