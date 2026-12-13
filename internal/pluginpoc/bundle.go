//go:build pluginpoc

package pluginpoc

import _ "embed"

// Build with pnpm --filter @frostagent/plugin-poc run build before using
// -tags pluginpoc. Only this fixed repository bundle can be loaded.
//
//go:embed bundle.js
var bundle string

func example() string { return bundle + "\nP6.dispatch;" }
