//go:build pluginpoc

package pluginpoc

import (
	"context"
	_ "embed"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Start loads only the embedded, data-only example. Host grants cannot
// expand the fixed permissions declared by this repository fixture.
func Start(ctx context.Context, registry *toolruntime.Registry, cfg Config) (*Runtime, error) {
	return start(ctx, registry, cfg, Permissions{Echo: true}, example())
}

// Build with pnpm --filter @frostagent/plugin-poc run build before using
// -tags pluginpoc. Only this fixed repository bundle can be loaded.
//
//go:embed bundle.js
var bundle string

func example() string { return bundle + "\nP6.dispatch;" }
