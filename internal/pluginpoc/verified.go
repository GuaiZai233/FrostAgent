//go:build plugins

package pluginpoc

import (
	"context"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

// OpenVerified starts an authenticated package with exactly its declared
// grants. The returned catalog carries no registration or host authority.
func OpenVerified(ctx context.Context, pkg plugins.Verified, grants []string) (*Session, Declaration, error) {
	if pkg.ID() == "" || !slices.Equal(grants, pkg.Permissions()) {
		return nil, Declaration{}, ErrDenied
	}
	return openDeclaredSession(ctx, pkg.DispatchScript(), grants)
}
