// Package pluginbackup implements centralized, owner-scoped backup, restore
// and purge for plugin storage, private files and deduplicated assets. It never
// executes business plugin code and never archives cache/temp data, native
// binaries or effective community grants.
package pluginbackup

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"

	"github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

const (
	FormatVersion   = 1
	MiddlewareID    = artifacts.ModuleID
	PluginsMember   = "plugins.json"
	AssetMemberRoot = "plugins/assets/"
	FileMemberRoot  = "plugins/files/"
)

var (
	ErrInvalid          = errors.New("plugin backup: invalid archive or request")
	ErrDowngrade        = errors.New("plugin backup: stored data version is newer than snapshot")
	ErrVersion          = errors.New("plugin backup: plugin does not support this data version")
	ErrMergeUnsupported = errors.New("plugin backup: custom merge is not implemented by this plugin")
	ErrUntrusted        = errors.New("plugin backup: untrusted or tampered plugin artifact")
	ErrMissingData      = errors.New("plugin backup: requested plugin data is not present")
)

// OwnerData is the detached, authority-free owner snapshot passed to a
// locally registered plugin-provided merge callback. It contains only data
// (storage rows/KV, private files and asset references/bytes), never grants,
// sessions, module payloads or host handles.
type OwnerData struct {
	PluginID      string                       `json:"plugin_id"`
	PluginVersion string                       `json:"plugin_version,omitempty"`
	Storage       *pluginstorage.OwnerSnapshot `json:"storage,omitempty"`
	Dirs          []string                     `json:"dirs,omitempty"`
	Files         []File                       `json:"files,omitempty"`
	FileBytes     map[string][]byte            `json:"file_bytes,omitempty"`
	AssetRefs     []AssetRef                   `json:"asset_refs,omitempty"`
	AssetBytes    map[string][]byte            `json:"asset_bytes,omitempty"`
}

// MergeFunc merges detached current and incoming owner snapshots. It must be
// pure data logic with no SQL, host or authority access.
type MergeFunc func(ctx context.Context, current, incoming OwnerData) (OwnerData, error)

// MergeCapability is an opt-in capability registered by trusted local plugin
// code for exactly one owner/plugin ID. SupportedVersion 0 means undeclared.
type MergeCapability struct {
	SupportedVersion int
	Merge            MergeFunc
}

type MergeLookup func(pluginID string) (MergeCapability, bool)

type RestoreOptions struct {
	MergeLookup MergeLookup
}

type Section struct {
	FormatVersion int         `json:"format_version"`
	Plugins       []Plugin    `json:"plugins"`
	AssetBlobs    []AssetBlob `json:"asset_blobs,omitempty"`
}

type Plugin struct {
	ID        string                       `json:"id"`
	Version   string                       `json:"version,omitempty"`
	Source    string                       `json:"source,omitempty"`
	Record    *Record                      `json:"record,omitempty"`
	Storage   *pluginstorage.OwnerSnapshot `json:"storage,omitempty"`
	Files     []File                       `json:"files,omitempty"`
	Dirs      []string                     `json:"dirs,omitempty"`
	AssetRefs []AssetRef                   `json:"asset_refs,omitempty"`
	// PreserveUnbackedData marks a legacy record-only reconstruction that must
	// not erase target storage/files/assets which that archive could not encode.
	PreserveUnbackedData bool `json:"-"`
}

type Record struct {
	ID             string   `json:"id"`
	Version        string   `json:"version,omitempty"`
	Source         string   `json:"source,omitempty"`
	StickerMode    string   `json:"sticker_mode,omitempty"`
	Artifact       string   `json:"artifact,omitempty"`
	ArtifactDigest string   `json:"artifact_digest,omitempty"`
	Installed      bool     `json:"installed,omitempty"`
	EnabledIntent  bool     `json:"enabled_intent,omitempty"`
	Count          uint64   `json:"count,omitempty"`
	Audit          []string `json:"audit,omitempty"`
}

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type AssetRef struct {
	RefID       string `json:"ref_id"`
	ContentHash string `json:"content_hash"`
	Size        int64  `json:"size"`
}

type AssetBlob struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

func ValidPluginID(id string) bool {
	if id == "" || len(id) > 256 || strings.TrimSpace(id) != id {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool {
		return unicode.IsControl(r)
	}) < 0
}

func FileMemberName(pluginID, virtualPath string) string {
	return FileMemberRoot + hex.EncodeToString([]byte(pluginID)) + "/" + virtualPath
}

func AssetMemberName(hash string) string {
	return AssetMemberRoot + hash
}

func validVirtualDataPath(path string) bool {
	if !strings.HasPrefix(path, "data/") || strings.ContainsAny(path, "\\:\x00") {
		return false
	}
	rest := strings.TrimPrefix(path, "data/")
	if rest == "" || strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		return false
	}
	for _, part := range strings.Split(rest, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		if strings.IndexFunc(part, func(r rune) bool {
			return unicode.IsControl(r) || r == '\\' || r == '/'
		}) >= 0 {
			return false
		}
	}
	return true
}
