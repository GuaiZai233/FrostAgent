package plugins

import (
	_ "embed"
	"encoding/json/v2"

	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
)

// Only the reviewed digest pins are linked into every build. Artifact bytes
// themselves are verified from caller/archive input and are never embedded
// unless the plugins build tag links the bundled envelopes.
//
//go:embed artifacts/trust.json
var trust []byte

// Verify rechecks an artifact envelope and its trust pin without executing or
// linking any plugin runtime. Builds without the plugins tag use this for
// data-only backup validation.
func Verify(id, raw string) (Verified, error) {
	var pins map[string]string
	if json.Unmarshal(trust, &pins) != nil {
		return Verified{}, ErrArtifact
	}
	return verify(id, raw, buildinfo.DisplayVersion(), pins)
}
