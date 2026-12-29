//go:build plugins

package pluginpoc

import (
	"context"
	"errors"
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
	RuntimeFault     func(error)
	Allowed          func(Scope) bool
	ToolEnabled      func(string) bool // live host policy for the complete registered name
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
	if (pkg.ID() != plugins.Bundled && pkg.ID() != plugins.Local) || registry == nil || !cfg.Config.valid() || cfg.Allowed == nil {
		return nil, ErrDenied
	}
	var count func(context.Context, Scope) (string, error)
	if slices.Contains(pkg.Permissions(), plugins.Count) {
		if cfg.Count == nil {
			return nil, ErrDenied
		}
		count = cfg.Count
	}
	s, d, err := OpenVerified(ctx, pkg, cfg.GrantsForPackage)
	if err != nil {
		return nil, err
	}
	if len(d.Tools) == 0 || len(d.Subscriptions) != 0 {
		return nil, errors.Join(ErrDenied, s.Close())
	}
	cfg.Grants = nil
	r := &Runtime{
		session: s, config: cfg.Config, fault: cfg.RuntimeFault, allowed: cfg.Allowed, count: count,
		toolEnabled: cfg.ToolEnabled,
		owner:       toolruntime.Owner{Source: toolruntime.Plugin, ID: pkg.ID(), Generation: cfg.Generation},
	}
	return r.prepare(registry, d.Tools)
}
