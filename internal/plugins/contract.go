//go:build plugins

// Package plugins manages trusted community installations and their approvals.
package plugins

import "github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"

// The live catalog and offline backups must agree on identity, validation
// errors and the exact bytes that were verified. Only the live catalog grants
// access or activates a package.
const (
	APIVersion  = artifacts.APIVersion
	MaxArtifact = artifacts.MaxArtifact
	Bundled     = artifacts.Bundled
	Local       = artifacts.Local
	Sticker     = artifacts.Sticker
	Echo        = artifacts.Echo
	Count       = artifacts.Count
	GoMode      = artifacts.GoMode
	PluginMode  = artifacts.PluginMode
	moduleID    = artifacts.ModuleID
)

var (
	ErrArtifact = artifacts.ErrArtifact
	ErrVersion  = artifacts.ErrVersion
	ErrRecord   = artifacts.ErrRecord
)

type Verified = artifacts.Verified

func Verify(id, raw string) (Verified, error) {
	return artifacts.Verify(id, raw)
}
