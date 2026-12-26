package pluginbackup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type RestorePolicy string

const (
	RestoreOverwrite RestorePolicy = "overwrite"
	RestoreSkip      RestorePolicy = "skip"
	RestoreMerge     RestorePolicy = "merge"
)

type Action struct {
	Plugin Plugin
	Policy RestorePolicy
}

// ValidateSection verifies archive structure, hashes and references without
// touching the target database or filesystem.
func ValidateSection(section *Section, fileBytes, assetBytes map[string][]byte) error {
	if section == nil {
		if len(fileBytes) != 0 || len(assetBytes) != 0 {
			return fmt.Errorf("%w: plugin members without plugins.json", ErrInvalid)
		}
		return nil
	}
	if section.FormatVersion != FormatVersion {
		return fmt.Errorf("%w: unsupported plugin backup format %d", ErrInvalid, section.FormatVersion)
	}
	seen := make(map[string]bool, len(section.Plugins))
	referencedFiles := make(map[string]bool)
	referencedHashes := make(map[string]int64)
	for _, plugin := range section.Plugins {
		if !ValidPluginID(plugin.ID) || seen[plugin.ID] {
			return fmt.Errorf("%w: invalid or duplicate plugin id %q", ErrInvalid, plugin.ID)
		}
		seen[plugin.ID] = true
		if plugin.Storage != nil {
			if err := pluginstorage.ValidateOwnerSnapshot(*plugin.Storage); err != nil {
				return fmt.Errorf("plugin %s storage: %w", plugin.ID, err)
			}
		}
		if plugin.Record != nil {
			if plugin.Record.ID != plugin.ID {
				return fmt.Errorf("%w: plugin record identity mismatch", ErrInvalid)
			}
			verified, err := verifyRecord(*plugin.Record)
			if err != nil {
				return fmt.Errorf("plugin %s artifact: %w", plugin.ID, err)
			}
			if plugin.Version != "" && verified.Version != "" && plugin.Version != verified.Version {
				return fmt.Errorf("%w: plugin %s version mismatch", ErrInvalid, plugin.ID)
			}
			if plugin.Source != "" && verified.Source != "" && plugin.Source != verified.Source {
				return fmt.Errorf("%w: plugin %s source mismatch", ErrInvalid, plugin.ID)
			}
		}
		dirPaths := make(map[string]bool, len(plugin.Dirs))
		for _, dir := range plugin.Dirs {
			if !validVirtualDataPath(dir) || dirPaths[dir] {
				return fmt.Errorf("%w: invalid or duplicate plugin directory %q", ErrInvalid, dir)
			}
			dirPaths[dir] = true
		}
		filePaths := make(map[string]bool, len(plugin.Files))
		for _, file := range plugin.Files {
			if dirPaths[file.Path] {
				return fmt.Errorf("%w: plugin file and directory collide", ErrInvalid)
			}
			if !validVirtualDataPath(file.Path) || filePaths[file.Path] {
				return fmt.Errorf("%w: invalid or duplicate plugin file %q", ErrInvalid, file.Path)
			}
			filePaths[file.Path] = true
			if file.Size < 0 || !validHash(file.SHA256) {
				return fmt.Errorf("%w: invalid plugin file metadata", ErrInvalid)
			}
			member := FileMemberName(plugin.ID, file.Path)
			data, ok := fileBytes[member]
			if !ok {
				return fmt.Errorf("%w: missing plugin file member", ErrInvalid)
			}
			sum := sha256.Sum256(data)
			if int64(len(data)) != file.Size || hex.EncodeToString(sum[:]) != file.SHA256 {
				return fmt.Errorf("%w: plugin file checksum mismatch", ErrInvalid)
			}
			referencedFiles[member] = true
		}
		refIDs := make(map[string]bool, len(plugin.AssetRefs))
		for _, ref := range plugin.AssetRefs {
			if ref.RefID == "" || len(ref.RefID) > 512 || refIDs[ref.RefID] || ref.Size < 0 || !validHash(ref.ContentHash) {
				return fmt.Errorf("%w: invalid or duplicate asset reference", ErrInvalid)
			}
			refIDs[ref.RefID] = true
			if existing, ok := referencedHashes[ref.ContentHash]; ok && existing != ref.Size {
				return fmt.Errorf("%w: conflicting asset reference size", ErrInvalid)
			}
			referencedHashes[ref.ContentHash] = ref.Size
		}
	}
	for name := range fileBytes {
		if !referencedFiles[name] {
			return fmt.Errorf("%w: unreferenced plugin file member", ErrInvalid)
		}
	}
	blobSet := make(map[string]int64, len(section.AssetBlobs))
	for _, blob := range section.AssetBlobs {
		if !validHash(blob.Hash) || blob.Size < 0 {
			return fmt.Errorf("%w: invalid asset blob metadata", ErrInvalid)
		}
		if _, duplicate := blobSet[blob.Hash]; duplicate {
			return fmt.Errorf("%w: duplicate asset blob metadata", ErrInvalid)
		}
		blobSet[blob.Hash] = blob.Size
	}
	if len(blobSet) != len(referencedHashes) {
		return fmt.Errorf("%w: asset blob set does not match references", ErrInvalid)
	}
	for hash, size := range referencedHashes {
		if blobSize, ok := blobSet[hash]; !ok || blobSize != size {
			return fmt.Errorf("%w: asset blob metadata does not match references", ErrInvalid)
		}
		data, ok := assetBytes[AssetMemberName(hash)]
		if !ok {
			return fmt.Errorf("%w: missing asset blob member", ErrInvalid)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != hash || int64(len(data)) != size {
			return fmt.Errorf("%w: asset blob checksum mismatch", ErrInvalid)
		}
	}
	for name := range assetBytes {
		hash, ok := strings.CutPrefix(name, AssetMemberRoot)
		if !ok {
			return fmt.Errorf("%w: invalid asset blob member", ErrInvalid)
		}
		if _, exists := blobSet[hash]; !exists {
			return fmt.Errorf("%w: unreferenced asset blob member", ErrInvalid)
		}
	}
	return nil
}

// PlanRestore validates per-plugin actions and target data versions before any
// mutation. Unselected target owners are untouched. With no explicit choices
// all plugins default to overwrite; once a non-empty choices map is supplied,
// every omitted plugin defaults to skip.
func PlanRestore(ctx context.Context, db *storage.DB, instanceID string, section *Section, choices map[string]RestorePolicy, emptyTarget bool) ([]Action, error) {
	return PlanRestoreWithOptions(ctx, db, instanceID, section, choices, emptyTarget, RestoreOptions{})
}

func PlanRestoreWithOptions(ctx context.Context, db *storage.DB, instanceID string, section *Section, choices map[string]RestorePolicy, emptyTarget bool, options RestoreOptions) ([]Action, error) {
	if section == nil {
		return nil, nil
	}
	for id, policy := range choices {
		if !ValidPluginID(id) {
			return nil, fmt.Errorf("%w: invalid plugin id %q", ErrInvalid, id)
		}
		if !slices.ContainsFunc(section.Plugins, func(plugin Plugin) bool { return plugin.ID == id }) {
			return nil, fmt.Errorf("%w: restore choice for absent plugin %q", ErrInvalid, id)
		}
		if policy != RestoreOverwrite && policy != RestoreSkip && policy != RestoreMerge {
			return nil, fmt.Errorf("%w: invalid restore policy %q", ErrInvalid, policy)
		}
	}
	blobsPresent, err := sqlTableExists(ctx, db, storage.PluginAssetBlobsTable)
	if err != nil {
		return nil, err
	}
	explicit := len(choices) > 0
	var actions []Action
	for _, plugin := range section.Plugins {
		policy := RestoreOverwrite
		if explicit {
			policy = RestoreSkip
		}
		if chosen, ok := choices[plugin.ID]; ok {
			policy = chosen
		}
		var capability MergeCapability
		if policy == RestoreMerge {
			if options.MergeLookup == nil {
				return nil, fmt.Errorf("%w: %s", ErrMergeUnsupported, plugin.ID)
			}
			lookedUp, ok := options.MergeLookup(plugin.ID)
			if !ok || lookedUp.Merge == nil {
				return nil, fmt.Errorf("%w: %s", ErrMergeUnsupported, plugin.ID)
			}
			capability = lookedUp
		}
		action := Action{Plugin: plugin, Policy: policy}
		actions = append(actions, action)
		if policy == RestoreSkip || emptyTarget || plugin.PreserveUnbackedData {
			continue
		}
		snapshotVersion := 0
		if plugin.Storage != nil {
			snapshotVersion = plugin.Storage.Version
		}
		current, err := pluginstorage.OwnerVersion(ctx, db, instanceID, plugin.ID)
		if err != nil {
			return nil, err
		}
		if current > snapshotVersion {
			return nil, fmt.Errorf("%w: plugin %s stored version %d, snapshot %d", ErrDowngrade, plugin.ID, current, snapshotVersion)
		}
		if policy == RestoreMerge && capability.SupportedVersion > 0 &&
			(current > capability.SupportedVersion || snapshotVersion > capability.SupportedVersion) {
			return nil, fmt.Errorf("%w: plugin %s supports version %d (current %d, snapshot %d)",
				ErrVersion, plugin.ID, capability.SupportedVersion, current, snapshotVersion)
		}
		if blobsPresent && len(plugin.AssetRefs) != 0 {
			for _, ref := range plugin.AssetRefs {
				var size int64
				err := db.SQL.QueryRowContext(ctx, db.Bind(`SELECT size FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id=? AND content_hash=?`), instanceID, ref.ContentHash).Scan(&size)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if size != ref.Size {
					return nil, fmt.Errorf("%w: asset blob size conflict", ErrInvalid)
				}
			}
		}
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].Plugin.ID < actions[j].Plugin.ID })
	return actions, nil
}
