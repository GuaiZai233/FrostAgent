// Package plugins implements the Host's trusted repository package contract.
// It has no JS dependency and never resolves URLs, paths or package names.
package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

const (
	APIVersion  = "1.1.0"
	MaxArtifact = 1 << 20
	Bundled     = "builtin"
	Local       = "localdemo"
	Sticker     = "sticker"
	Echo        = "demo.echo"
	Count       = "demo.count"
)

var (
	stickerPermissions = []string{"agent.tools.register", "agent.plugin_context.modify", "stickers.read", "stickers.collect", "stickers.summarize", "messages.send"}
	ErrArtifact        = errors.New("untrusted or invalid plugin artifact")
	ErrVersion         = errors.New("incompatible plugin API or Host version")
)

type manifest struct {
	Name    string         `json:"name"`
	Version string         `json:"version"`
	API     string         `json:"api_version"`
	Host    jsontext.Value `json:"frostagent_version"`
	Main    string         `json:"main"`
}

// Verified carries immutable, authenticated bytes from the same envelope as
// the metadata. Its zero value is not executable.
type Verified struct {
	metadata    manifest
	permissions []string
	script      string
}

func (v Verified) ID() string            { return v.metadata.Name }
func (v Verified) Version() string       { return v.metadata.Version }
func (v Verified) Permissions() []string { return slices.Clone(v.permissions) }
func (v Verified) Script() string        { return v.script }
func (v Verified) NewerThan(version string) bool {
	return fullVersion(version) && semver.Compare("v"+v.Version(), "v"+version) > 0
}

// The catalogue key binds the installation channel as well as the expected
// identity. Uploading the bundled bytes via the local channel is not allowed.
func verify(id, raw, host string, pins map[string]string) (Verified, error) {
	if len(raw) == 0 || len(raw) > MaxArtifact {
		return Verified{}, ErrArtifact
	}
	sum := sha256.Sum256([]byte(raw))
	digest := hex.EncodeToString(sum[:])
	switch id {
	case Bundled:
		if pins["bundled.json"] != digest {
			return Verified{}, ErrArtifact
		}
	case Sticker:
		if pins["sticker.json"] != digest && pins["sticker-upgrade.json"] != digest {
			return Verified{}, ErrArtifact
		}
	case Local:
		if pins["local.json"] != digest && pins["local-upgrade.json"] != digest {
			return Verified{}, ErrArtifact
		}
	default:
		return Verified{}, ErrArtifact
	}
	var pkg struct {
		Metadata    manifest `json:"metadata"`
		Permissions []string `json:"permissions"`
		Script      string   `json:"main.js"`
	}
	if json.Unmarshal([]byte(raw), &pkg, json.RejectUnknownMembers(true)) != nil {
		return Verified{}, ErrArtifact
	}
	m := pkg.Metadata
	validPermissions := slices.Equal(pkg.Permissions, []string{Echo}) || slices.Equal(pkg.Permissions, []string{Echo, Count})
	if id == Sticker {
		validPermissions = slices.Equal(pkg.Permissions, stickerPermissions)
	}
	if m.Name != id || !fullVersion(m.Version) || m.Main != "main.js" || strings.TrimSpace(pkg.Script) == "" ||
		!validPermissions {
		return Verified{}, ErrArtifact
	}
	// Only omission means unconstrained; explicit null and empty values
	// must not turn a malformed constraint into an implicit wildcard.
	var hostRange string
	if !matches(APIVersion, m.API) || (m.Host != nil && (json.Unmarshal(m.Host, &hostRange) != nil || !matches(host, hostRange))) {
		return Verified{}, ErrVersion
	}
	return Verified{m, pkg.Permissions, pkg.Script}, nil
}

// x/mod accepts shorthand v1 and v1.2. Plugin versions must be full SemVer.
func fullVersion(v string) bool {
	core, _, _ := strings.Cut(v, "+")
	core, _, _ = strings.Cut(core, "-")
	return strings.Count(core, ".") == 2 && semver.IsValid("v"+v)
}

// Exact versions may select a prerelease. Ranges are deliberately limited to
// stable caret constraints and conjunctions of full comparison terms.
func matches(version, constraint string) bool {
	if !fullVersion(version) {
		return false
	}
	v := "v" + version
	if fullVersion(constraint) {
		return semver.Compare(v, "v"+constraint) == 0
	}
	if semver.Prerelease(v) != "" {
		return false
	}
	if min, ok := strings.CutPrefix(constraint, "^"); ok {
		low := "v" + min
		if !fullVersion(min) || semver.Prerelease(low) != "" || semver.Compare(v, low) < 0 {
			return false
		}
		switch {
		case semver.Major(low) != "v0":
			return semver.Major(v) == semver.Major(low)
		case semver.MajorMinor(low) != "v0.0":
			return semver.MajorMinor(v) == semver.MajorMinor(low)
		default:
			return semver.Compare(v, low) == 0
		}
	}
	terms := strings.Fields(constraint)
	for _, term := range terms {
		op := ""
		for _, prefix := range []string{">=", "<=", ">", "<"} {
			if strings.HasPrefix(term, prefix) {
				op = prefix
				break
			}
		}
		bound := term[len(op):]
		if op == "" || !fullVersion(bound) || semver.Prerelease("v"+bound) != "" {
			return false
		}
		cmp := semver.Compare(v, "v"+bound)
		if (op == ">=" && cmp < 0) || (op == "<=" && cmp > 0) || (op == ">" && cmp <= 0) || (op == "<" && cmp >= 0) {
			return false
		}
	}
	return len(terms) > 0
}
