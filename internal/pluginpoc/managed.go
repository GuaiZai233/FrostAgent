//go:build plugins

package pluginpoc

import (
	"context"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Managed supplies Host-owned authority, never values from JavaScript. The
// gate and counter are tied to one immutable management revision. Count runs
// at most once per call, under the same lock as retirement of this binding.
type Managed struct {
	Config
	GrantsForPackage []string
	Allowed          func(Scope) bool
	Count            func(context.Context, Scope) (string, error)
}

// StartVerified does not accept raw source. The zero value of Verified and
// partial/extra grants fail closed even if accidentally passed by the caller.
func StartVerified(ctx context.Context, registry *toolruntime.Registry, pkg plugins.Verified, cfg Managed) (*Runtime, error) {
	candidate, err := PrepareVerified(ctx, registry, pkg, cfg)
	if err != nil {
		return nil, err
	}
	return candidate.Publish(ctx, nil)
}

func PrepareVerified(ctx context.Context, registry *toolruntime.Registry, pkg plugins.Verified, cfg Managed) (*Candidate, error) {
	if (pkg.ID() != plugins.Bundled && pkg.ID() != plugins.Local) || cfg.Allowed == nil || !slices.Equal(pkg.Permissions(), cfg.GrantsForPackage) {
		return nil, ErrDenied
	}
	b := binding{id: pkg.ID(), allowed: cfg.Allowed}
	if slices.Contains(pkg.Permissions(), plugins.Count) {
		if cfg.Count == nil {
			return nil, ErrDenied
		}
		b.count = cfg.Count
	}
	cfg.Grants = nil
	return prepareBound(ctx, registry, cfg.Config, Permissions{Echo: true}, pkg.Script()+"\nP7.dispatch;", b)
}
