package artifacts

type legacyDispatch uint8

const (
	legacyEcho legacyDispatch = iota + 1
	legacyCount
	legacySticker
)

// These whole-artifact SHA-256 pins are frozen at 494a0a9. Regenerating the
// current catalog must neither drop previously approved bytes nor select an
// old transport for a different artifact with the same manifest.
func frozenDispatch(digest string) (string, legacyDispatch) {
	switch digest {
	case "4f269c4079f26f649f8b351508ea35859c6b865f28721a0afd8f5f1f6362b37b": // bundled.json
		return Bundled, legacyEcho
	case "cc86c97ee0fb6cf9aba8e7cad61b10cb1ad77188fa3663fcc9ea25aad5d97495": // local.json
		return Local, legacyEcho
	case "67be138871679d3eb9b14cc843a1e757988ce25aad05c8e5952b9df51936631f": // local-upgrade.json
		return Local, legacyCount
	case "06c5c4c11639085d6b6eabc5677581f796cdb972d662c3737188a5c0484bc81a", // sticker.json
		"92ea36d4ac71518cf69cb0a37df0b2bfc964e77bb13c577fa599a7456588321a": // sticker-upgrade.json
		return Sticker, legacySticker
	default:
		return "", 0
	}
}

func dispatchProfile(id, digest string, pins map[string]string) (legacyDispatch, bool) {
	if legacyID, legacy := frozenDispatch(digest); legacy != 0 {
		return legacy, id == legacyID
	}
	switch id {
	case Bundled:
		return 0, pins["bundled.json"] == digest
	case Local:
		return 0, pins["local.json"] == digest || pins["local-upgrade.json"] == digest
	case Sticker:
		return 0, pins["sticker.json"] == digest || pins["sticker-upgrade.json"] == digest
	default:
		return 0, false
	}
}
