package pluginbackup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Lock returns the shared instance quota lock. Callers hold it across a
// consistent export/restore and across runtime stop/start orchestration.
func Lock(db *storage.DB, instanceDir, instanceID string) (func(), error) {
	manager, err := pluginquota.NewManager(db, instanceDir, instanceID)
	if err != nil {
		return nil, err
	}
	return manager.Lock(), nil
}

// ApplyToEmpty restores plugin data into a newly created empty instance.
func ApplyToEmpty(ctx context.Context, db *storage.DB, instanceID, instanceDir string, section *Section, fileBytes, assetBytes map[string][]byte) error {
	if section == nil {
		return nil
	}
	if err := ValidateSection(section, fileBytes, assetBytes); err != nil {
		return err
	}
	actions, err := PlanRestore(ctx, db, instanceID, section, nil, true)
	if err != nil {
		return err
	}
	return applyActions(ctx, db, instanceID, instanceDir, actions, fileBytes, assetBytes)
}

// RestoreInto restores selected plugin entries into an existing instance,
// honoring overwrite/skip and rejecting downgrade and unimplemented merge.
func RestoreInto(ctx context.Context, db *storage.DB, instanceID, instanceDir string, section *Section, fileBytes, assetBytes map[string][]byte, choices map[string]RestorePolicy) ([]string, error) {
	return RestoreIntoWithOptions(ctx, db, instanceID, instanceDir, section, fileBytes, assetBytes, choices, RestoreOptions{})
}

func RestoreIntoWithOptions(ctx context.Context, db *storage.DB, instanceID, instanceDir string, section *Section, fileBytes, assetBytes map[string][]byte, choices map[string]RestorePolicy, options RestoreOptions) ([]string, error) {
	if section == nil {
		return nil, nil
	}
	if err := ValidateSection(section, fileBytes, assetBytes); err != nil {
		return nil, err
	}
	actions, err := PlanRestoreWithOptions(ctx, db, instanceID, section, choices, false, options)
	if err != nil {
		return nil, err
	}
	hasMutation := false
	for _, action := range actions {
		if action.Policy == RestoreOverwrite || action.Policy == RestoreMerge {
			hasMutation = true
			break
		}
	}
	if !hasMutation {
		return []string{}, nil
	}
	actions, fileBytes, assetBytes, err = resolveMerges(ctx, db, instanceID, instanceDir, actions, fileBytes, assetBytes, options.MergeLookup)
	if err != nil {
		return nil, err
	}
	if err := applyActions(ctx, db, instanceID, instanceDir, actions, fileBytes, assetBytes); err != nil {
		return nil, err
	}
	applied := []string{}
	for _, action := range actions {
		if action.Policy == RestoreOverwrite {
			applied = append(applied, action.Plugin.ID)
		}
	}
	sort.Strings(applied)
	return applied, nil
}

func ensureDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: unsafe directory %s", ErrInvalid, filepath.Base(path))
	}
	return nil
}

type stagedFileDir struct {
	ownerDir   string
	targetData string
	stagedData string
	tempDir    string
	backupData string
	hadOld     bool
	swapped    bool
}

type stagedAsset struct {
	hash     string
	target   string
	temp     string
	backup   string
	hadOld   bool
	replaced bool
	created  bool
}

type fsTransaction struct {
	files  []*stagedFileDir
	assets []*stagedAsset
}

func (t *fsTransaction) rollback() {
	for i := len(t.files) - 1; i >= 0; i-- {
		item := t.files[i]
		if item.swapped {
			_ = os.RemoveAll(item.targetData)
			if item.hadOld {
				_ = os.Rename(item.backupData, item.targetData)
			}
		}
		_ = os.RemoveAll(item.tempDir)
	}
	for i := len(t.assets) - 1; i >= 0; i-- {
		asset := t.assets[i]
		if asset.temp != "" {
			_ = os.Remove(asset.temp)
		}
		if asset.replaced {
			_ = os.Remove(asset.target)
			if asset.hadOld {
				_ = os.Rename(asset.backup, asset.target)
			}
		} else if asset.created {
			_ = os.Remove(asset.target)
		}
	}
}

func (t *fsTransaction) finish() {
	for _, item := range t.files {
		_ = os.RemoveAll(item.tempDir)
		if item.hadOld {
			_ = os.RemoveAll(item.backupData)
		}
	}
	for _, asset := range t.assets {
		if asset.hadOld && asset.backup != "" {
			_ = os.Remove(asset.backup)
		}
	}
}

func randomSuffix() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "restore"
	}
	return hex.EncodeToString(raw)
}

func stageFiles(instanceDir string, actions []Action, fileBytes map[string][]byte) (*fsTransaction, error) {
	fsx := &fsTransaction{}
	for _, action := range actions {
		if action.Policy != RestoreOverwrite || action.Plugin.PreserveUnbackedData {
			continue
		}
		plugin := action.Plugin
		base := filepath.Join(instanceDir, "plugin-files")
		if err := ensureDir(instanceDir); err != nil {
			fsx.rollback()
			return nil, err
		}
		if err := ensureDir(base); err != nil {
			fsx.rollback()
			return nil, err
		}
		ownerDir := filepath.Join(base, hex.EncodeToString([]byte(plugin.ID)))
		if err := ensureDir(ownerDir); err != nil {
			fsx.rollback()
			return nil, err
		}
		tempDir, err := os.MkdirTemp(instanceDir, ".plugin-restore-")
		if err != nil {
			fsx.rollback()
			return nil, err
		}
		stagedData := filepath.Join(tempDir, "data")
		if err := os.Mkdir(stagedData, 0700); err != nil {
			_ = os.RemoveAll(tempDir)
			fsx.rollback()
			return nil, err
		}
		item := &stagedFileDir{
			ownerDir: ownerDir, targetData: filepath.Join(ownerDir, "data"),
			stagedData: stagedData, tempDir: tempDir,
			backupData: filepath.Join(instanceDir, ".plugin-backup-"+randomSuffix()),
		}
		fsx.files = append(fsx.files, item)
		for _, dir := range plugin.Dirs {
			rest := strings.TrimPrefix(dir, "data/")
			if err := os.MkdirAll(filepath.Join(stagedData, filepath.FromSlash(rest)), 0700); err != nil {
				fsx.rollback()
				return nil, err
			}
		}
		for _, file := range plugin.Files {
			rest := strings.TrimPrefix(file.Path, "data/")
			target := filepath.Join(stagedData, filepath.FromSlash(rest))
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				fsx.rollback()
				return nil, err
			}
			data, ok := fileBytes[FileMemberName(plugin.ID, file.Path)]
			if !ok {
				fsx.rollback()
				return nil, fmt.Errorf("%w: missing plugin file bytes", ErrInvalid)
			}
			if err := os.WriteFile(target, data, 0600); err != nil {
				fsx.rollback()
				return nil, err
			}
		}
	}
	return fsx, nil
}

func prepareAssets(instanceDir string, needed map[string]int64, assetBytes map[string][]byte) ([]*stagedAsset, error) {
	if len(needed) == 0 {
		return nil, nil
	}
	if err := ensureDir(instanceDir); err != nil {
		return nil, err
	}
	dir := filepath.Join(instanceDir, "plugin-assets")
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	hashes := make([]string, 0, len(needed))
	for hash := range needed {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	var staged []*stagedAsset
	for _, hash := range hashes {
		data, ok := assetBytes[AssetMemberName(hash)]
		if !ok {
			for _, asset := range staged {
				_ = os.Remove(asset.temp)
			}
			return nil, fmt.Errorf("%w: missing asset blob bytes", ErrInvalid)
		}
		target := filepath.Join(dir, hash)
		if info, err := os.Lstat(target); err == nil {
			if !info.Mode().IsRegular() {
				for _, asset := range staged {
					_ = os.Remove(asset.temp)
				}
				return nil, fmt.Errorf("%w: invalid asset blob file", ErrInvalid)
			}
			existing, err := os.ReadFile(target)
			if err == nil {
				sum := sha256.Sum256(existing)
				if hex.EncodeToString(sum[:]) == hash && int64(len(existing)) == int64(len(data)) {
					continue
				}
			}
			asset := &stagedAsset{hash: hash, target: target, backup: target + ".backup-" + randomSuffix(), hadOld: true}
			temp, err := writeTemp(dir, hash, data)
			if err != nil {
				for _, asset := range staged {
					_ = os.Remove(asset.temp)
				}
				return nil, err
			}
			asset.temp = temp
			staged = append(staged, asset)
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			for _, asset := range staged {
				_ = os.Remove(asset.temp)
			}
			return nil, err
		}
		temp, err := writeTemp(dir, hash, data)
		if err != nil {
			for _, asset := range staged {
				_ = os.Remove(asset.temp)
			}
			return nil, err
		}
		staged = append(staged, &stagedAsset{hash: hash, target: target, temp: temp})
	}
	return staged, nil
}

func writeTemp(dir, prefix string, data []byte) (string, error) {
	file, err := os.CreateTemp(dir, "."+prefix+".tmp-")
	if err != nil {
		return "", err
	}
	name := file.Name()
	if _, err := file.Write(data); err != nil {
		file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func applyActions(ctx context.Context, db *storage.DB, instanceID, instanceDir string, actions []Action, fileBytes, assetBytes map[string][]byte) error {
	applied := make([]Action, 0, len(actions))
	for _, action := range actions {
		if action.Policy == RestoreOverwrite {
			applied = append(applied, action)
		}
	}
	if len(applied) == 0 {
		return nil
	}
	if err := pluginstorage.EnsureOwnerSchema(ctx, db); err != nil {
		return err
	}
	if err := pluginquota.EnsureSchema(ctx, db); err != nil {
		return err
	}

	neededBlobs := make(map[string]int64)
	for _, action := range applied {
		for _, ref := range action.Plugin.AssetRefs {
			neededBlobs[ref.ContentHash] = ref.Size
		}
	}

	fsx, err := stageFiles(instanceDir, actions, fileBytes)
	if err != nil {
		return err
	}
	assetsStaged, err := prepareAssets(instanceDir, neededBlobs, assetBytes)
	if err != nil {
		fsx.rollback()
		return err
	}
	fsx.assets = assetsStaged

	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		fsx.rollback()
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			fsx.rollback()
		}
	}()
	quota, err := pluginquota.NewManager(db, instanceDir, instanceID)
	if err != nil {
		return err
	}
	quotaQ := quotaTxQuerier{db: db, tx: tx}
	enforceQuota := false
	for _, action := range applied {
		instanceLimit, pluginLimit, limitErr := quota.LimitsForQuerier(ctx, quotaQ, action.Plugin.ID)
		if limitErr != nil {
			return limitErr
		}
		if instanceLimit > 0 || pluginLimit > 0 {
			enforceQuota = true
			break
		}
	}
	var beforeQuota pluginquota.Snapshot
	if enforceQuota {
		beforeQuota, err = quota.UsageInQuerier(ctx, quotaQ)
		if err != nil {
			return err
		}
	}

	for _, action := range applied {
		plugin := action.Plugin
		if !plugin.PreserveUnbackedData {
			snapshot := pluginstorage.OwnerSnapshot{}
			if plugin.Storage != nil {
				snapshot = *plugin.Storage
			}
			if err := pluginstorage.RestoreOwnerTx(ctx, db, tx, instanceID, plugin.ID, snapshot); err != nil {
				return fmt.Errorf("restore storage owner %s: %w", plugin.ID, err)
			}
			if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? AND plugin_id=?`), instanceID, plugin.ID); err != nil {
				return fmt.Errorf("clear asset refs %s: %w", plugin.ID, err)
			}
			for _, ref := range plugin.AssetRefs {
				if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO `+storage.PluginAssetRefsTable+` (instance_id, plugin_id, ref_id, content_hash, size) VALUES (?,?,?,?,?)`), instanceID, plugin.ID, ref.RefID, ref.ContentHash, ref.Size); err != nil {
					return fmt.Errorf("insert asset ref %s: %w", plugin.ID, err)
				}
			}
		}
		if err := applyRecordTx(ctx, db, tx, instanceID, plugin.ID, plugin.Record); err != nil {
			return err
		}
	}
	orphanHashes, err := reconcileAssetsTx(ctx, db, tx, instanceID)
	if err != nil {
		return err
	}
	if err := applyFilesystem(fsx); err != nil {
		return err
	}
	if enforceQuota {
		afterQuota, err := quota.UsageInQuerier(ctx, quotaQ)
		if err != nil {
			return err
		}
		for _, action := range applied {
			if err := quota.CheckTransition(action.Plugin.ID, beforeQuota, afterQuota); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	fsx.finish()
	for _, hash := range orphanHashes {
		_ = os.Remove(filepath.Join(instanceDir, "plugin-assets", hash))
	}
	return nil
}

func applyFilesystem(fsx *fsTransaction) error {
	for _, item := range fsx.files {
		if info, err := os.Lstat(item.targetData); err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: unsafe plugin data directory", ErrInvalid)
			}
			if err := os.Rename(item.targetData, item.backupData); err != nil {
				return err
			}
			item.hadOld = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(item.stagedData, item.targetData); err != nil {
			if item.hadOld {
				_ = os.Rename(item.backupData, item.targetData)
			}
			return err
		}
		item.swapped = true
	}
	for _, asset := range fsx.assets {
		if asset.hadOld {
			if err := os.Rename(asset.target, asset.backup); err != nil {
				return err
			}
		}
		if err := os.Rename(asset.temp, asset.target); err != nil {
			if asset.hadOld {
				_ = os.Rename(asset.backup, asset.target)
			}
			return err
		}
		asset.temp = ""
		if asset.hadOld {
			asset.replaced = true
		} else {
			asset.hadOld = true
			asset.created = true
			asset.backup = ""
		}
	}
	return nil
}

func reconcileAssetsTx(ctx context.Context, db *storage.DB, tx *sql.Tx, instanceID string) ([]string, error) {
	counts := make(map[string]int64)
	rows, err := tx.QueryContext(ctx, db.Bind(`SELECT content_hash, COUNT(*) FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? GROUP BY content_hash`), instanceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var hash string
		var count int64
		if err := rows.Scan(&hash, &count); err != nil {
			rows.Close()
			return nil, err
		}
		counts[hash] = count
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	existing := make(map[string]int64)
	rows, err = tx.QueryContext(ctx, db.Bind(`SELECT content_hash, size FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id=?`), instanceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var hash string
		var size int64
		if err := rows.Scan(&hash, &size); err != nil {
			rows.Close()
			return nil, err
		}
		existing[hash] = size
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var refSizes = make(map[string]int64)
	rows, err = tx.QueryContext(ctx, db.Bind(`SELECT content_hash, MAX(size) FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? GROUP BY content_hash`), instanceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var hash string
		var size int64
		if err := rows.Scan(&hash, &size); err != nil {
			rows.Close()
			return nil, err
		}
		refSizes[hash] = size
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var orphan []string
	for hash, count := range counts {
		size := refSizes[hash]
		if existingSize, ok := existing[hash]; ok {
			if existingSize != size {
				return nil, fmt.Errorf("%w: asset blob size conflict", ErrInvalid)
			}
			if _, err := tx.ExecContext(ctx, db.Bind(`UPDATE `+storage.PluginAssetBlobsTable+` SET ref_count=? WHERE instance_id=? AND content_hash=?`), count, instanceID, hash); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO `+storage.PluginAssetBlobsTable+` (instance_id, content_hash, size, ref_count) VALUES (?,?,?,?)`), instanceID, hash, size, count); err != nil {
			return nil, err
		}
	}
	for hash := range existing {
		if _, ok := counts[hash]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id=? AND content_hash=?`), instanceID, hash); err != nil {
			return nil, err
		}
		orphan = append(orphan, hash)
	}
	sort.Strings(orphan)
	return orphan, nil
}

// PurgeOwnerData removes only one owner's logical/physical tables, KV, storage
// version, private files, asset references (with last-reference blob cleanup)
// and owner quota row. Other owners and shared physical assets are preserved.
func PurgeOwnerData(ctx context.Context, db *storage.DB, instanceID, instanceDir, pluginID string) error {
	if !ValidPluginID(pluginID) || instanceID == "" || strings.TrimSpace(instanceDir) == "" {
		return ErrInvalid
	}
	installed, err := ManagedPluginInstalled(ctx, db, instanceID, pluginID)
	if err != nil {
		return err
	}
	if installed {
		return fmt.Errorf("%w: purge is residual-only; uninstall plugin %s first", ErrInvalid, pluginID)
	}
	unlock, err := Lock(db, instanceDir, instanceID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := pluginstorage.EnsureOwnerSchema(ctx, db); err != nil {
		return err
	}
	if err := pluginquota.EnsureSchema(ctx, db); err != nil {
		return err
	}
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := pluginstorage.PurgeOwnerTx(ctx, db, tx, instanceID, pluginID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, db.Bind(`SELECT content_hash FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID)
	if err != nil {
		return err
	}
	var affected []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return err
		}
		affected = append(affected, hash)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
		return err
	}
	var orphan []string
	for _, hash := range affected {
		var count int64
		if err := tx.QueryRowContext(ctx, db.Bind(`SELECT COUNT(*) FROM `+storage.PluginAssetRefsTable+` WHERE instance_id=? AND content_hash=?`), instanceID, hash).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			result, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id=? AND content_hash=?`), instanceID, hash)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n > 0 {
				orphan = append(orphan, hash)
			}
		} else {
			if _, err := tx.ExecContext(ctx, db.Bind(`UPDATE `+storage.PluginAssetBlobsTable+` SET ref_count=? WHERE instance_id=? AND content_hash=?`), count, instanceID, hash); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+storage.PluginResourceQuotasTable+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	filesBase := filepath.Join(instanceDir, "plugin-files")
	if info, err := os.Lstat(filesBase); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: unsafe plugin files directory", ErrInvalid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ownerDir := filepath.Join(filesBase, hex.EncodeToString([]byte(pluginID)))
	if info, err := os.Lstat(ownerDir); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: unsafe plugin files directory", ErrInvalid)
		}
		if err := os.RemoveAll(ownerDir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(orphan) != 0 {
		assetBase := filepath.Join(instanceDir, "plugin-assets")
		if info, err := os.Lstat(assetBase); err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: unsafe plugin asset directory", ErrInvalid)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			orphan = nil
		} else {
			return err
		}
	}
	for _, hash := range orphan {
		if err := os.Remove(filepath.Join(instanceDir, "plugin-assets", hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return purgePluginRecordData(ctx, db, instanceID, pluginID)
}
