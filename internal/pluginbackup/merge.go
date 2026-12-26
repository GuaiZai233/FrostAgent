package pluginbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// JSONMergeCapability adapts a plugin-provided pure JSON callback into the
// owner-scoped merge capability used by restore planning. The snapshots are
// detached JSON documents; no database, host or authority handles are exposed.
func JSONMergeCapability(fn func(context.Context, []byte, []byte) ([]byte, error), supportedVersion int) MergeCapability {
	if fn == nil {
		return MergeCapability{}
	}
	return MergeCapability{
		SupportedVersion: supportedVersion,
		Merge: func(ctx context.Context, current, incoming OwnerData) (OwnerData, error) {
			currentJSON, err := json.Marshal(current)
			if err != nil {
				return OwnerData{}, fmt.Errorf("%w: encode current owner snapshot: %v", ErrInvalid, err)
			}
			incomingJSON, err := json.Marshal(incoming)
			if err != nil {
				return OwnerData{}, fmt.Errorf("%w: encode incoming owner snapshot: %v", ErrInvalid, err)
			}
			raw, err := fn(ctx, currentJSON, incomingJSON)
			if err != nil {
				return OwnerData{}, err
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			var result OwnerData
			if err := decoder.Decode(&result); err != nil {
				return OwnerData{}, fmt.Errorf("%w: invalid merge result: %v", ErrInvalid, err)
			}
			if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
				return OwnerData{}, fmt.Errorf("%w: trailing merge result content", ErrInvalid)
			}
			return result, nil
		},
	}
}

// MergeCapabilityAvailable reports whether an opt-in capability exists and its
// declared supported storage version (when present) accepts both snapshots.
func MergeCapabilityAvailable(plugin Plugin, targetVersion int, lookup MergeLookup) (MergeCapability, bool) {
	if lookup == nil || plugin.PreserveUnbackedData {
		return MergeCapability{}, false
	}
	capability, ok := lookup(plugin.ID)
	if !ok || capability.Merge == nil {
		return MergeCapability{}, false
	}
	snapshotVersion := 0
	if plugin.Storage != nil {
		snapshotVersion = plugin.Storage.Version
	}
	if capability.SupportedVersion > 0 &&
		(targetVersion > capability.SupportedVersion || snapshotVersion > capability.SupportedVersion) {
		return capability, false
	}
	return capability, true
}

func cloneOwnerData(data OwnerData) (OwnerData, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return OwnerData{}, err
	}
	var out OwnerData
	if err := json.Unmarshal(raw, &out); err != nil {
		return OwnerData{}, err
	}
	return out, nil
}

func cloneBytesMap(source map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(source))
	for key, value := range source {
		out[key] = append([]byte(nil), value...)
	}
	return out
}

func exportOwnerData(ctx context.Context, db *storage.DB, instanceID, instanceDir, pluginID string) (OwnerData, error) {
	snapshot, err := pluginstorage.ExportOwner(ctx, db, instanceID, pluginID)
	if err != nil {
		return OwnerData{}, err
	}
	files, dirs, memberBytes, err := exportFiles(instanceDir, pluginID)
	if err != nil {
		return OwnerData{}, err
	}
	fileBytes := make(map[string][]byte, len(files))
	for _, file := range files {
		data, ok := memberBytes[FileMemberName(pluginID, file.Path)]
		if !ok {
			return OwnerData{}, fmt.Errorf("%w: missing current plugin file bytes", ErrInvalid)
		}
		fileBytes[file.Path] = append([]byte(nil), data...)
	}
	memberAssets := map[string][]byte{}
	blobSizes := map[string]int64{}
	refs, err := exportAssetRefs(ctx, db, instanceID, instanceDir, pluginID, memberAssets, blobSizes)
	if err != nil {
		return OwnerData{}, err
	}
	assetBytes := make(map[string][]byte, len(refs))
	for _, ref := range refs {
		data, ok := memberAssets[AssetMemberName(ref.ContentHash)]
		if !ok {
			return OwnerData{}, fmt.Errorf("%w: missing current asset bytes", ErrInvalid)
		}
		assetBytes[ref.ContentHash] = append([]byte(nil), data...)
	}
	return OwnerData{
		PluginID: pluginID, Storage: &snapshot, Dirs: dirs, Files: files,
		FileBytes: fileBytes, AssetRefs: refs, AssetBytes: assetBytes,
	}, nil
}

func incomingOwnerData(plugin Plugin, fileBytes, assetBytes map[string][]byte) (OwnerData, error) {
	snapshot := pluginstorage.OwnerSnapshot{}
	if plugin.Storage != nil {
		snapshot = *plugin.Storage
	}
	// Deep-clone the storage snapshot and bytes so callbacks can never retain
	// references into archive or target state.
	base := OwnerData{PluginID: plugin.ID, PluginVersion: plugin.Version, Storage: &snapshot,
		Dirs: append([]string(nil), plugin.Dirs...), Files: append([]File(nil), plugin.Files...),
		FileBytes: map[string][]byte{}, AssetRefs: append([]AssetRef(nil), plugin.AssetRefs...), AssetBytes: map[string][]byte{}}
	for _, file := range plugin.Files {
		data, ok := fileBytes[FileMemberName(plugin.ID, file.Path)]
		if !ok {
			return OwnerData{}, fmt.Errorf("%w: missing incoming plugin file bytes", ErrInvalid)
		}
		base.FileBytes[file.Path] = append([]byte(nil), data...)
	}
	for _, ref := range plugin.AssetRefs {
		data, ok := assetBytes[AssetMemberName(ref.ContentHash)]
		if !ok {
			return OwnerData{}, fmt.Errorf("%w: missing incoming asset bytes", ErrInvalid)
		}
		base.AssetBytes[ref.ContentHash] = append([]byte(nil), data...)
	}
	return cloneOwnerData(base)
}

func validateMergedOwnerData(pluginID, incomingVersion string, result OwnerData, supportedVersion int) error {
	if result.PluginID != pluginID {
		return fmt.Errorf("%w: merge result identity %q does not match %q", ErrInvalid, result.PluginID, pluginID)
	}
	if result.PluginVersion != incomingVersion {
		return fmt.Errorf("%w: merge result version %q does not match %q", ErrVersion, result.PluginVersion, incomingVersion)
	}
	snapshot := pluginstorage.OwnerSnapshot{}
	if result.Storage != nil {
		snapshot = *result.Storage
	}
	if err := pluginstorage.ValidateOwnerSnapshot(snapshot); err != nil {
		return fmt.Errorf("merged storage: %w", err)
	}
	if supportedVersion > 0 && snapshot.Version > supportedVersion {
		return fmt.Errorf("%w: merge result version %d exceeds supported %d", ErrVersion, snapshot.Version, supportedVersion)
	}
	dirs := make(map[string]bool, len(result.Dirs))
	for _, dir := range result.Dirs {
		if !validVirtualDataPath(dir) || dirs[dir] {
			return fmt.Errorf("%w: invalid or duplicate merged directory %q", ErrInvalid, dir)
		}
		dirs[dir] = true
	}
	files := make(map[string]bool, len(result.Files))
	for _, file := range result.Files {
		if !validVirtualDataPath(file.Path) || files[file.Path] || dirs[file.Path] || file.Size < 0 || !validHash(file.SHA256) {
			return fmt.Errorf("%w: invalid merged file %q", ErrInvalid, file.Path)
		}
		data, ok := result.FileBytes[file.Path]
		if !ok {
			return fmt.Errorf("%w: missing merged file bytes for %q", ErrInvalid, file.Path)
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != file.Size || hex.EncodeToString(sum[:]) != file.SHA256 {
			return fmt.Errorf("%w: merged file checksum mismatch for %q", ErrInvalid, file.Path)
		}
		files[file.Path] = true
	}
	for path := range result.FileBytes {
		if !files[path] {
			return fmt.Errorf("%w: unreferenced merged file bytes %q", ErrInvalid, path)
		}
	}
	refIDs := make(map[string]bool, len(result.AssetRefs))
	referencedHashes := make(map[string]int64, len(result.AssetRefs))
	for _, ref := range result.AssetRefs {
		if ref.RefID == "" || len(ref.RefID) > 512 || refIDs[ref.RefID] || ref.Size < 0 || !validHash(ref.ContentHash) {
			return fmt.Errorf("%w: invalid merged asset reference", ErrInvalid)
		}
		refIDs[ref.RefID] = true
		if existing, ok := referencedHashes[ref.ContentHash]; ok && existing != ref.Size {
			return fmt.Errorf("%w: conflicting merged asset reference size", ErrInvalid)
		}
		referencedHashes[ref.ContentHash] = ref.Size
		data, ok := result.AssetBytes[ref.ContentHash]
		if !ok {
			return fmt.Errorf("%w: missing merged asset bytes", ErrInvalid)
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != ref.Size || hex.EncodeToString(sum[:]) != ref.ContentHash {
			return fmt.Errorf("%w: merged asset content mismatch", ErrInvalid)
		}
	}
	for hash := range result.AssetBytes {
		if _, ok := referencedHashes[hash]; !ok {
			return fmt.Errorf("%w: unreferenced merged asset bytes %s", ErrInvalid, hash)
		}
	}
	return nil
}

func resolveMerges(ctx context.Context, db *storage.DB, instanceID, instanceDir string, actions []Action, fileBytes, assetBytes map[string][]byte, lookup MergeLookup) ([]Action, map[string][]byte, map[string][]byte, error) {
	hasMerge := false
	for _, action := range actions {
		if action.Policy == RestoreMerge {
			hasMerge = true
			break
		}
	}
	if !hasMerge {
		return actions, fileBytes, assetBytes, nil
	}
	if lookup == nil {
		return nil, nil, nil, ErrMergeUnsupported
	}
	outActions := append([]Action(nil), actions...)
	outFiles := cloneBytesMap(fileBytes)
	outAssets := cloneBytesMap(assetBytes)
	for i := range outActions {
		action := &outActions[i]
		if action.Policy != RestoreMerge {
			continue
		}
		capability, ok := lookup(action.Plugin.ID)
		if !ok || capability.Merge == nil {
			return nil, nil, nil, fmt.Errorf("%w: %s", ErrMergeUnsupported, action.Plugin.ID)
		}
		current, err := exportOwnerData(ctx, db, instanceID, instanceDir, action.Plugin.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		incoming, err := incomingOwnerData(action.Plugin, fileBytes, assetBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		if capability.SupportedVersion > 0 {
			currentVersion := 0
			if current.Storage != nil {
				currentVersion = current.Storage.Version
			}
			incomingVersion := 0
			if incoming.Storage != nil {
				incomingVersion = incoming.Storage.Version
			}
			if currentVersion > capability.SupportedVersion || incomingVersion > capability.SupportedVersion {
				return nil, nil, nil, fmt.Errorf("%w: plugin %s supports version %d (current %d, incoming %d)",
					ErrVersion, action.Plugin.ID, capability.SupportedVersion, currentVersion, incomingVersion)
			}
		}
		merged, err := capability.Merge(ctx, current, incoming)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("merge plugin %s: %w", action.Plugin.ID, err)
		}
		if err := validateMergedOwnerData(action.Plugin.ID, action.Plugin.Version, merged, capability.SupportedVersion); err != nil {
			return nil, nil, nil, fmt.Errorf("merge plugin %s: %w", action.Plugin.ID, err)
		}
		prefix := FileMemberRoot + hex.EncodeToString([]byte(action.Plugin.ID)) + "/"
		for name := range outFiles {
			if strings.HasPrefix(name, prefix) {
				delete(outFiles, name)
			}
		}
		for _, file := range merged.Files {
			data := merged.FileBytes[file.Path]
			outFiles[FileMemberName(action.Plugin.ID, file.Path)] = append([]byte(nil), data...)
		}
		for hash, data := range merged.AssetBytes {
			outAssets[AssetMemberName(hash)] = append([]byte(nil), data...)
		}
		action.Plugin.Storage = merged.Storage
		action.Plugin.Dirs = append([]string(nil), merged.Dirs...)
		action.Plugin.Files = append([]File(nil), merged.Files...)
		action.Plugin.AssetRefs = append([]AssetRef(nil), merged.AssetRefs...)
		action.Policy = RestoreOverwrite
	}
	return outActions, outFiles, outAssets, nil
}
