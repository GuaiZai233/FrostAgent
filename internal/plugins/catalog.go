//go:build plugins

package plugins

import _ "embed"

// Only the distributed package and the reviewed digests enter the binary.
// Local installation must supply the actual, byte-for-byte signed-off file.
//
//go:embed artifacts/bundled.json
var bundled string

//go:embed artifacts/sticker.json
var stickerDefault string

//go:embed artifacts/sticker-upgrade.json
var stickerAlternative string
