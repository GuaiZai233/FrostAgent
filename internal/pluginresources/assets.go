package pluginresources

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// AssetsService stores content-addressed blobs once per instance while every
// caller owns independent opaque references. Content hashes are never access
// tokens; only the owning caller's reference ID grants access.
type AssetsService struct {
	db          *storage.DB
	instanceDir string
	instanceID  string
	quota       *pluginquota.Manager
}

func NewAssetsService(db *storage.DB, instanceDir, instanceID string, quota *pluginquota.Manager) (*AssetsService, error) {
	if db == nil || db.SQL == nil || strings.TrimSpace(instanceDir) == "" || strings.TrimSpace(instanceID) == "" {
		return nil, pluginquota.ErrInvalid
	}
	return &AssetsService{db: db, instanceDir: instanceDir, instanceID: instanceID, quota: quota}, nil
}

func (s *AssetsService) lock() func() {
	if s.quota == nil {
		return func() {}
	}
	return s.quota.Lock()
}

func (s *AssetsService) ensure(ctx context.Context) error {
	if s.quota != nil {
		return s.quota.Ensure(ctx)
	}
	return pluginquota.EnsureSchema(ctx, s.db)
}

func (s *AssetsService) assetDir() string {
	return filepath.Join(s.instanceDir, "plugin-assets")
}

func (s *AssetsService) ensureAssetDir() error {
	if err := os.MkdirAll(s.assetDir(), 0700); err != nil {
		return err
	}
	info, err := os.Lstat(s.assetDir())
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrInvalidPath
	}
	return nil
}

func randomRefID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

type AssetsPutRequest struct {
	DataBase64 string `json:"dataBase64"`
}

type AssetsRefRequest struct {
	Ref string `json:"ref"`
}

func (s *AssetsService) handlePut(ctx context.Context, input any) (any, error) {
	var req AssetsPutRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(req.DataBase64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid bytes", pluginquota.ErrInvalid)
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	refID, err := randomRefID()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	size := int64(len(data))

	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureAssetDir(); err != nil {
		return nil, err
	}
	var storedSize int64
	blobExists := true
	err = s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT size FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash).Scan(&storedSize)
	if errors.Is(err, sql.ErrNoRows) {
		blobExists = false
	} else if err != nil {
		return nil, err
	} else if storedSize != size {
		return nil, fmt.Errorf("%w: content hash size mismatch", pluginquota.ErrInvalid)
	}
	if s.quota != nil {
		instanceLimit, pluginLimit, err := s.quota.ApplicableLimitsLocked(ctx, owner)
		if err != nil {
			return nil, err
		}
		if instanceLimit > 0 || pluginLimit > 0 {
			before, err := s.quota.SnapshotLocked(ctx)
			if err != nil {
				return nil, err
			}
			instanceDelta := size
			if blobExists {
				instanceDelta = 0
			}
			if err := s.quota.CheckGrowth(before, owner, size, instanceDelta); err != nil {
				return nil, err
			}
		}
	}
	created, err := s.writeBlob(hash, data)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		if created {
			_ = os.Remove(filepath.Join(s.assetDir(), hash))
		}
		return nil, err
	}
	defer tx.Rollback()
	if blobExists {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`UPDATE `+storage.PluginAssetBlobsTable+` SET ref_count = ref_count + 1 WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash); err != nil {
			if created {
				_ = os.Remove(filepath.Join(s.assetDir(), hash))
			}
			return nil, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`INSERT INTO `+storage.PluginAssetBlobsTable+` (instance_id, content_hash, size, ref_count) VALUES (?, ?, ?, 1)`), s.instanceID, hash, size); err != nil {
			if created {
				_ = os.Remove(filepath.Join(s.assetDir(), hash))
			}
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, s.db.Bind(`INSERT INTO `+storage.PluginAssetRefsTable+` (instance_id, plugin_id, ref_id, content_hash, size) VALUES (?, ?, ?, ?, ?)`), s.instanceID, owner, refID, hash, size); err != nil {
		if created {
			_ = os.Remove(filepath.Join(s.assetDir(), hash))
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		if created {
			_ = os.Remove(filepath.Join(s.assetDir(), hash))
		}
		return nil, err
	}
	return refID, nil
}

func (s *AssetsService) writeBlob(hash string, data []byte) (bool, error) {
	target := filepath.Join(s.assetDir(), hash)
	existed := false
	if info, err := os.Lstat(target); err == nil {
		existed = true
		if info.IsDir() {
			return false, ErrInvalidPath
		}
		if info.Mode().IsRegular() && info.Size() == int64(len(data)) {
			return false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	suffix, err := randomRefID()
	if err != nil {
		return false, err
	}
	tmp := target + ".tmp-" + suffix
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return false, err
	}
	if existed {
		_ = os.Remove(target)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return existed, err
	}
	return !existed, nil
}

func (s *AssetsService) handleGet(ctx context.Context, input any) (any, error) {
	var req AssetsRefRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	if req.Ref == "" {
		return nil, pluginquota.ErrInvalid
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	var hash string
	err = s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT content_hash FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? AND plugin_id = ? AND ref_id = ?`), s.instanceID, owner, req.Ref).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.assetDir(), hash))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func (s *AssetsService) handleRemove(ctx context.Context, input any) (any, error) {
	var req AssetsRefRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	if req.Ref == "" {
		return nil, pluginquota.ErrInvalid
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var hash string
	err = tx.QueryRowContext(ctx, s.db.Bind(`SELECT content_hash FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? AND plugin_id = ? AND ref_id = ?`), s.instanceID, owner, req.Ref).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? AND plugin_id = ? AND ref_id = ?`), s.instanceID, owner, req.Ref); err != nil {
		return nil, err
	}
	deleteHash := ""
	var refCount int64
	err = tx.QueryRowContext(ctx, s.db.Bind(`SELECT ref_count FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash).Scan(&refCount)
	if errors.Is(err, sql.ErrNoRows) {
		deleteHash = hash
	} else if err != nil {
		return nil, err
	} else if refCount <= 1 {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash); err != nil {
			return nil, err
		}
		deleteHash = hash
	} else {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`UPDATE `+storage.PluginAssetBlobsTable+` SET ref_count = ref_count - 1 WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if deleteHash != "" {
		if err := os.Remove(filepath.Join(s.assetDir(), deleteHash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return true, nil
}

// Cleanup reconciles reference counts and removes unreferenced blob leftovers.
func (s *AssetsService) Cleanup(ctx context.Context) error {
	unlock := s.lock()
	defer unlock()
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if err := s.ensureAssetDir(); err != nil {
		return err
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	counts := make(map[string]int64)
	rows, err := tx.QueryContext(ctx, s.db.Bind(`SELECT content_hash, COUNT(*) FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? GROUP BY content_hash`), s.instanceID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var hash string
		var count int64
		if err := rows.Scan(&hash, &count); err != nil {
			rows.Close()
			return err
		}
		counts[hash] = count
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	type blobRow struct {
		hash     string
		size     int64
		refCount int64
	}
	var blobs []blobRow
	rows, err = tx.QueryContext(ctx, s.db.Bind(`SELECT content_hash, size, ref_count FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ?`), s.instanceID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var blob blobRow
		if err := rows.Scan(&blob.hash, &blob.size, &blob.refCount); err != nil {
			rows.Close()
			return err
		}
		blobs = append(blobs, blob)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	valid := make(map[string]bool)
	for _, blob := range blobs {
		count := counts[blob.hash]
		if count == 0 {
			if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ? AND content_hash = ?`), s.instanceID, blob.hash); err != nil {
				return err
			}
			continue
		}
		delete(counts, blob.hash)
		if blob.refCount != count {
			if _, err := tx.ExecContext(ctx, s.db.Bind(`UPDATE `+storage.PluginAssetBlobsTable+` SET ref_count = ? WHERE instance_id = ? AND content_hash = ?`), count, s.instanceID, blob.hash); err != nil {
				return err
			}
		}
		valid[blob.hash] = true
	}
	for hash := range counts {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? AND content_hash = ?`), s.instanceID, hash); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.assetDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !valid[entry.Name()] {
			if err := os.Remove(filepath.Join(s.assetDir(), entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func assetsOperations(s *AssetsService) map[string]pluginlife.Handler {
	return map[string]pluginlife.Handler{
		"put":    s.handlePut,
		"get":    s.handleGet,
		"remove": s.handleRemove,
	}
}
