//go:build plugins

package plugins

import (
	_ "embed"
	"encoding/json/v2"

	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
)

// Only the distributed package and the reviewed digests enter the binary.
// Local installation must supply the actual, byte-for-byte signed-off file.
//
//go:embed artifacts/bundled.json
var bundled string

//go:embed artifacts/sticker.json
var stickerDefault string

//go:embed artifacts/sticker-upgrade.json
var stickerAlternative string

//go:embed artifacts/trust.json
var trust []byte

func Verify(id, raw string) (Verified, error) {
	var pins map[string]string
	if json.Unmarshal(trust, &pins) != nil {
		return Verified{}, ErrArtifact
	}
	return verify(id, raw, buildinfo.DisplayVersion(), pins)
}
