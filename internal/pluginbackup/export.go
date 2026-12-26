package pluginbackup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Export collects selected (or all, when selected is nil) plugin owners from a
// consistent database view and the instance's private file/asset directories.
// A non-nil empty selection is rejected instead of silently exporting all.
// Callers that need a consistent cross-resource snapshot should hold Lock and
// call this inside db.ReadSnapshot.
func Export(ctx context.Context, db *storage.DB, instanceID, instanceDir string, selected []string) (*Section, map[string][]byte, map[string][]byte, error) {
	if instanceID == "" || strings.TrimSpace(instanceDir) == "" {
		return nil, nil, nil, ErrInvalid
	}
	if selected != nil && len(selected) == 0 {
		return nil, nil, nil, fmt.Errorf("%w: explicit plugin selection is empty", ErrInvalid)
	}
	records, err := exportP7Records(ctx, db, instanceID)
	if err != nil {
		return nil, nil, nil, err
	}
	recordsByID := make(map[string]Record, len(records))
	for _, rec := range records {
		recordsByID[rec.ID] = rec
	}
	owners, err := instanceOwners(ctx, db, instanceID, instanceDir)
	if err != nil {
		return nil, nil, nil, err
	}
	for id := range recordsByID {
		owners[id] = true
	}
	chosen := make(map[string]bool)
	filter := make(map[string]bool)
	for _, id := range selected {
		if !ValidPluginID(id) {
			return nil, nil, nil, fmt.Errorf("%w: invalid plugin id %q", ErrInvalid, id)
		}
		if filter[id] {
			return nil, nil, nil, fmt.Errorf("%w: duplicate plugin selection %q", ErrInvalid, id)
		}
		filter[id] = true
		if !owners[id] {
			return nil, nil, nil, fmt.Errorf("%w: %s", ErrMissingData, id)
		}
		chosen[id] = true
	}
	if len(filter) == 0 {
		for id := range owners {
			chosen[id] = true
		}
	}
	ids := make([]string, 0, len(chosen))
	for id := range chosen {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	section := &Section{FormatVersion: FormatVersion, Plugins: []Plugin{}}
	fileBytes := make(map[string][]byte)
	assetBytes := make(map[string][]byte)
	blobSizes := make(map[string]int64)
	for _, id := range ids {
		item := Plugin{ID: id}
		if rec, ok := recordsByID[id]; ok {
			copied := rec
			item.Record = &copied
			item.Version = rec.Version
			item.Source = rec.Source
		}
		storageSnapshot, err := pluginstorage.ExportOwner(ctx, db, instanceID, id)
		if err != nil {
			return nil, nil, nil, err
		}
		if storageSnapshot.Version != 0 || len(storageSnapshot.Tables) != 0 || len(storageSnapshot.KV) != 0 {
			item.Storage = &storageSnapshot
		}
		files, dirs, bytesMap, err := exportFiles(instanceDir, id)
		if err != nil {
			return nil, nil, nil, err
		}
		item.Files = files
		item.Dirs = dirs
		for name, data := range bytesMap {
			fileBytes[name] = data
		}
		refs, err := exportAssetRefs(ctx, db, instanceID, instanceDir, id, assetBytes, blobSizes)
		if err != nil {
			return nil, nil, nil, err
		}
		item.AssetRefs = refs
		section.Plugins = append(section.Plugins, item)
	}
	for hash, size := range blobSizes {
		section.AssetBlobs = append(section.AssetBlobs, AssetBlob{Hash: hash, Size: size})
	}
	sort.Slice(section.AssetBlobs, func(i, j int) bool { return section.AssetBlobs[i].Hash < section.AssetBlobs[j].Hash })
	if err := ValidateSection(section, fileBytes, assetBytes); err != nil {
		return nil, nil, nil, err
	}
	return section, fileBytes, assetBytes, nil
}

func sqlTableExists(ctx context.Context, db *storage.DB, table string) (bool, error) {
	var count int64
	var err error
	if db.Backend == storage.Postgres {
		err = db.SQL.QueryRowContext(ctx, db.Bind(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?`), table).Scan(&count)
	} else {
		err = db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count)
	}
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// OwnerIDs lists plugin IDs that have persistent storage, files, asset
// references or a P7 plugin record in this instance.
func OwnerIDs(ctx context.Context, db *storage.DB, instanceID, instanceDir string) ([]string, error) {
	owners, err := instanceOwners(ctx, db, instanceID, instanceDir)
	if err != nil {
		return nil, err
	}
	records, err := exportP7Records(ctx, db, instanceID)
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		owners[rec.ID] = true
	}
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func instanceOwners(ctx context.Context, db *storage.DB, instanceID, instanceDir string) (map[string]bool, error) {
	owners := make(map[string]bool)
	storageOwners, err := pluginstorage.OwnerList(ctx, db, instanceID)
	if err != nil {
		return nil, err
	}
	for _, id := range storageOwners {
		if ValidPluginID(id) {
			owners[id] = true
		}
	}
	present, err := sqlTableExists(ctx, db, storage.PluginAssetRefsTable)
	if err != nil {
		return nil, err
	}
	if present {
		rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT DISTINCT plugin_id FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ?`), instanceID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if ValidPluginID(id) {
				owners[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	base := filepath.Join(instanceDir, "plugin-files")
	entries, err := os.ReadDir(base)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else {
		for _, entry := range entries {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			decoded, err := hex.DecodeString(entry.Name())
			if err != nil || len(decoded) == 0 {
				continue
			}
			if id := string(decoded); ValidPluginID(id) {
				owners[id] = true
			}
		}
	}
	return owners, nil
}

func exportFiles(instanceDir, pluginID string) ([]File, []string, map[string][]byte, error) {
	files := []File{}
	dirs := []string{}
	bytesMap := make(map[string][]byte)
	base := filepath.Join(instanceDir, "plugin-files")
	ownerDir := filepath.Join(base, hex.EncodeToString([]byte(pluginID)))
	for _, dir := range []string{base, ownerDir, filepath.Join(ownerDir, "data")} {
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return files, dirs, bytesMap, nil
			}
			return nil, nil, nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, nil, fmt.Errorf("%w: unsafe plugin file directory", ErrInvalid)
		}
	}
	dataDir := filepath.Join(ownerDir, "data")
	err := filepath.WalkDir(dataDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink in plugin private files", ErrInvalid)
		}
		if entry.IsDir() {
			if path == dataDir {
				return nil
			}
			rel, err := filepath.Rel(ownerDir, path)
			if err != nil {
				return err
			}
			virtual := filepath.ToSlash(rel)
			if !validVirtualDataPath(virtual) {
				return fmt.Errorf("%w: invalid plugin directory path", ErrInvalid)
			}
			dirs = append(dirs, virtual)
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular plugin file", ErrInvalid)
		}
		rel, err := filepath.Rel(ownerDir, path)
		if err != nil {
			return err
		}
		virtual := filepath.ToSlash(rel)
		if !validVirtualDataPath(virtual) {
			return fmt.Errorf("%w: invalid plugin file path", ErrInvalid)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		files = append(files, File{Path: virtual, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
		bytesMap[FileMemberName(pluginID, virtual)] = data
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	sort.Strings(dirs)
	return files, dirs, bytesMap, nil
}

func exportAssetRefs(ctx context.Context, db *storage.DB, instanceID, instanceDir, pluginID string, assetBytes map[string][]byte, blobSizes map[string]int64) ([]AssetRef, error) {
	refs := []AssetRef{}
	refsPresent, err := sqlTableExists(ctx, db, storage.PluginAssetRefsTable)
	if err != nil {
		return nil, err
	}
	if !refsPresent {
		return refs, nil
	}
	blobsPresent, err := sqlTableExists(ctx, db, storage.PluginAssetBlobsTable)
	if err != nil {
		return nil, err
	}
	rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT ref_id, content_hash, size FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? AND plugin_id=? ORDER BY ref_id`), instanceID, pluginID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ref AssetRef
		if err := rows.Scan(&ref.RefID, &ref.ContentHash, &ref.Size); err != nil {
			rows.Close()
			return nil, err
		}
		if ref.RefID == "" || len(ref.RefID) > 512 || ref.Size < 0 || !validHash(ref.ContentHash) {
			rows.Close()
			return nil, fmt.Errorf("%w: invalid asset reference", ErrInvalid)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if !blobsPresent {
			return nil, fmt.Errorf("%w: asset reference without blob metadata", ErrInvalid)
		}
		var size int64
		err := db.SQL.QueryRowContext(ctx, db.Bind(`SELECT size FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id=? AND content_hash=?`), instanceID, ref.ContentHash).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: asset reference points to missing blob", ErrInvalid)
		}
		if err != nil {
			return nil, err
		}
		if size != ref.Size {
			return nil, fmt.Errorf("%w: asset reference size mismatch", ErrInvalid)
		}
		if known, ok := blobSizes[ref.ContentHash]; ok {
			if known != size {
				return nil, fmt.Errorf("%w: conflicting asset blob size", ErrInvalid)
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(instanceDir, "plugin-assets", ref.ContentHash))
		if err != nil {
			return nil, fmt.Errorf("%w: read asset blob: %v", ErrInvalid, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != ref.ContentHash || int64(len(data)) != size {
			return nil, fmt.Errorf("%w: asset blob content mismatch", ErrInvalid)
		}
		blobSizes[ref.ContentHash] = size
		assetBytes[AssetMemberName(ref.ContentHash)] = data
	}
	return refs, nil
}

func validHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
