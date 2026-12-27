package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

const (
	ModuleID   = "frostagent.plugins"
	GoMode     = "go"
	PluginMode = "plugin"
)

var ErrRecord = errors.New("invalid or unsupported plugin record")

// BackupRecord is the centralized plugin backup representation of a trusted
// installed artifact and its non-authorizing configuration. Effective grants
// are intentionally absent and can never be restored from an archive.
type BackupRecord struct {
	ID             string   `json:"id"`
	Version        string   `json:"version,omitempty"`
	Source         string   `json:"source,omitempty"`
	StickerMode    string   `json:"stickerMode,omitempty"`
	Artifact       string   `json:"artifact,omitempty"`
	ArtifactDigest string   `json:"artifactDigest,omitempty"`
	Installed      bool     `json:"installed,omitempty"`
	EnabledIntent  bool     `json:"enabledIntent,omitempty"`
	Count          uint64   `json:"count,omitempty"`
	Audit          []string `json:"audit,omitempty"`
}

// legacyRecord mirrors the persisted P7 JSON contract for data-only parsing.
// Grants/session fields must be accepted (so existing records parse) but are
// ignored and never copied into backup records or sanitized payloads.
type legacyRecord struct {
	StickerMode             string   `json:"stickerMode,omitempty"`
	Revision                string   `json:"revision"`
	Artifact                string   `json:"artifact"`
	ApprovedDigest          string   `json:"approvedDigest"`
	Enabled                 bool     `json:"enabled"`
	EnabledIntent           bool     `json:"enabledIntent,omitempty"`
	RequiresReauthorization bool     `json:"requiresReauthorization,omitempty"`
	Grants                  []string `json:"grants"`
	Sessions                []string `json:"sessions"`
	AllSessions             bool     `json:"allSessions"`
	Count                   uint64   `json:"count"`
	Audit                   []string `json:"audit"`
	Reserve                 string   `json:"revocationReserve"`
}

func BackupRecordID(id string) bool {
	return id == Bundled || id == Local || id == Sticker
}

// ExportBackupRecords returns detached P7 plugin records decoded directly from
// module_payloads. It works in both plugin and non-plugin builds, includes
// installed and uninstalled residual records, fails closed on malformed or
// untrusted managed records, and never carries grants/sessions/approval digests.
func ExportBackupRecords(ctx context.Context, db *storage.DB, instance string) ([]BackupRecord, error) {
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		return nil, err
	}
	out := []BackupRecord{}
	for _, row := range rows {
		if row.ModuleID != ModuleID || !BackupRecordID(row.RecordID) {
			continue
		}
		fmtVersion := row.FormatVersion
		if fmtVersion != 1 {
			return nil, fmt.Errorf("%w: unsupported plugin record format %d", ErrArtifact, fmtVersion)
		}
		rec, err := ParseLegacyBackupRecord(row.RecordID, row.Data)
		if err != nil {
			return nil, fmt.Errorf("plugin %s record: %w", row.RecordID, err)
		}
		out = append(out, rec)
	}
	return out, nil
}

// LegacyRecordInstalled reports whether a managed P7 record currently has an
// installed artifact. Malformed records fail closed with an error rather than
// being treated as residual data.
func LegacyRecordInstalled(ctx context.Context, db *storage.DB, instance, id string) (bool, error) {
	if !BackupRecordID(id) {
		return false, nil
	}
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.ModuleID != ModuleID || row.RecordID != id {
			continue
		}
		if row.FormatVersion != 1 {
			return false, ErrRecord
		}
		var raw legacyRecord
		if jsonv2.Unmarshal(row.Data, &raw, jsonv2.RejectUnknownMembers(true)) != nil || raw.Revision == "" {
			return false, ErrRecord
		}
		return raw.Artifact != "", nil
	}
	return false, nil
}

// ParseLegacyBackupRecord extracts non-authorizing fields from a legacy
// module_payloads record. Legacy grants are ignored by design.
func ParseLegacyBackupRecord(id string, data []byte) (BackupRecord, error) {
	if !BackupRecordID(id) {
		return BackupRecord{}, ErrRecord
	}
	var raw legacyRecord
	if jsonv2.Unmarshal(data, &raw, jsonv2.RejectUnknownMembers(true)) != nil || raw.Revision == "" {
		return BackupRecord{}, ErrRecord
	}
	rec := BackupRecord{
		ID: id, StickerMode: raw.StickerMode, Artifact: raw.Artifact,
		EnabledIntent: raw.Enabled || raw.EnabledIntent,
		Count:         raw.Count, Audit: slices.Clone(raw.Audit),
	}
	if rec.Artifact != "" {
		sum := sha256.Sum256([]byte(rec.Artifact))
		rec.ArtifactDigest = hex.EncodeToString(sum[:])
	}
	return VerifyBackupRecord(rec)
}

// VerifyBackupRecord rechecks identity, version, source and digest and applies
// the repository's existing trusted artifact verification. Returned records
// are normalized and never carry grants.
func VerifyBackupRecord(rec BackupRecord) (BackupRecord, error) {
	if !BackupRecordID(rec.ID) {
		return BackupRecord{}, fmt.Errorf("%w: unsupported community plugin %q", ErrArtifact, rec.ID)
	}
	out := rec
	out.Audit = slices.Clone(rec.Audit)
	if out.StickerMode != "" && out.StickerMode != GoMode && out.StickerMode != PluginMode {
		return BackupRecord{}, ErrRecord
	}
	if out.ID == Sticker {
		if out.StickerMode == "" {
			out.StickerMode = PluginMode
		}
	} else if out.StickerMode != "" {
		return BackupRecord{}, ErrRecord
	}
	expectedSource := "local"
	if out.ID == Bundled || out.ID == Sticker {
		expectedSource = "bundled"
	}
	if out.Source == "" {
		out.Source = expectedSource
	}
	if out.Source != expectedSource {
		return BackupRecord{}, fmt.Errorf("%w: plugin %s source %q does not match %q", ErrArtifact, out.ID, out.Source, expectedSource)
	}
	if out.Artifact == "" {
		out.Installed = false
		out.Version = ""
		out.ArtifactDigest = ""
		// Enabled intent is residual metadata and must survive uninstalled/data
		// only snapshots even when there is no artifact to run yet.
		return out, nil
	}
	sum := sha256.Sum256([]byte(out.Artifact))
	digest := hex.EncodeToString(sum[:])
	if out.ArtifactDigest != "" && out.ArtifactDigest != digest {
		return BackupRecord{}, fmt.Errorf("%w: plugin %s artifact digest mismatch", ErrArtifact, out.ID)
	}
	out.ArtifactDigest = digest
	verified, err := Verify(out.ID, out.Artifact)
	if err != nil {
		return BackupRecord{}, err
	}
	if out.Version != "" && out.Version != verified.Version() {
		return BackupRecord{}, fmt.Errorf("%w: plugin %s version %q does not match artifact %q", ErrVersion, out.ID, out.Version, verified.Version())
	}
	out.Version = verified.Version()
	out.Installed = true
	return out, nil
}

// SanitizedRecordData builds the stored P7 record for a restored snapshot:
// artifact/config/count/audit and enabled intent are kept, while every
// effective grant, session scope and approval digest is cleared.
func SanitizedRecordData(rec BackupRecord) ([]byte, error) {
	verified, err := VerifyBackupRecord(rec)
	if err != nil {
		return nil, err
	}
	// Omit the approval/grant fields entirely so no effective grant or session
	// scope can leak through restored module payloads or later exports.
	payload := struct {
		StickerMode             string   `json:"stickerMode,omitempty"`
		Revision                string   `json:"revision"`
		Artifact                string   `json:"artifact,omitempty"`
		EnabledIntent           bool     `json:"enabledIntent,omitempty"`
		RequiresReauthorization bool     `json:"requiresReauthorization,omitempty"`
		Count                   uint64   `json:"count,omitempty"`
		Audit                   []string `json:"audit,omitempty"`
	}{
		StickerMode: verified.StickerMode, Revision: uuid.NewString(),
		Artifact: verified.Artifact, EnabledIntent: verified.EnabledIntent,
		RequiresReauthorization: true, Count: verified.Count, Audit: slices.Clone(verified.Audit),
	}
	return json.Marshal(payload)
}

// SanitizeModulePayload converts a restored legacy plugin module record in
// place. The generated payload is checked with the standard module limits.
func SanitizeModulePayload(ctx context.Context, db *storage.DB, instance, id string, raw []byte) error {
	rec, err := ParseLegacyBackupRecord(id, raw)
	if err != nil {
		return err
	}
	data, err := SanitizedRecordData(rec)
	if err != nil {
		return err
	}
	payload := storage.ModulePayload{ModuleID: ModuleID, RecordID: id, FormatVersion: 1, Data: data}
	payload.SHA256 = storage.ModulePayloadDigest(data)
	if err := storage.ValidateModulePayloads([]storage.ModulePayload{payload}); err != nil {
		return err
	}
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM module_payloads WHERE instance_id=? AND module_id=? AND record_id=?`), instance, ModuleID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO module_payloads(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind) VALUES (?,?,?,?,?,?,0)`), instance, ModuleID, id, 1, base64Encode(data), payload.SHA256); err != nil {
		return err
	}
	return tx.Commit()
}

// SanitizeLegacyPluginModules rewrites every restored P7 module record so all
// imported grants are revoked even when the archive predates plugin backups.
func SanitizeLegacyPluginModules(ctx context.Context, db *storage.DB, instance string) error {
	rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT record_id, payload_base64 FROM module_payloads WHERE instance_id=? AND module_id=?`), instance, ModuleID)
	if err != nil {
		return err
	}
	type pending struct {
		id  string
		raw []byte
	}
	var jobs []pending
	for rows.Next() {
		var id, encoded string
		if err := rows.Scan(&id, &encoded); err != nil {
			rows.Close()
			return err
		}
		if !BackupRecordID(id) {
			continue
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			rows.Close()
			return fmt.Errorf("invalid plugin module payload encoding: %w", err)
		}
		jobs = append(jobs, pending{id: id, raw: raw})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, job := range jobs {
		if err := SanitizeModulePayload(ctx, db, instance, job.id, job.raw); err != nil {
			return err
		}
	}
	return nil
}

// PurgeUninstalledRecordData clears the residual count of an uninstalled P7
// record using only data-only parsing/sanitization. Audit history is kept, a
// purge entry is appended, and any pre-existing grant fields are removed.
func PurgeUninstalledRecordData(ctx context.Context, db *storage.DB, instance, pluginID string) error {
	if !BackupRecordID(pluginID) || pluginID == Sticker {
		return nil
	}
	rows, err := db.ModulePayloads(ctx, instance)
	if err != nil {
		return err
	}
	var found *storage.ModulePayload
	for i := range rows {
		row := rows[i]
		if row.ModuleID == ModuleID && row.RecordID == pluginID {
			found = &row
			break
		}
	}
	if found == nil {
		return nil
	}
	if found.FormatVersion != 1 {
		return fmt.Errorf("%w: unsupported plugin record format %d", ErrRecord, found.FormatVersion)
	}
	rec, err := ParseLegacyBackupRecord(pluginID, found.Data)
	if err != nil {
		return err
	}
	if rec.Installed {
		return fmt.Errorf("%w: plugin %s is installed", ErrRecord, pluginID)
	}
	rec.Count = 0
	rec.Audit = append(slices.Clone(rec.Audit), time.Now().UTC().Format(time.RFC3339Nano)+" purge")
	data, err := SanitizedRecordData(rec)
	if err != nil {
		return err
	}
	payload := storage.ModulePayload{ModuleID: ModuleID, RecordID: pluginID, FormatVersion: 1, Data: data}
	payload.SHA256 = storage.ModulePayloadDigest(data)
	if err := storage.ValidateModulePayloads([]storage.ModulePayload{payload}); err != nil {
		return err
	}
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM module_payloads WHERE instance_id=? AND module_id=? AND record_id=?`), instance, ModuleID, pluginID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO module_payloads(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind) VALUES (?,?,?,?,?,?,?)`), instance, ModuleID, pluginID, 1, base64Encode(data), payload.SHA256, found.RequiresRebind); err != nil {
		return err
	}
	return tx.Commit()
}

func base64Encode(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}
