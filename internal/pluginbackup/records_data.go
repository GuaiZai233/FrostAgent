package pluginbackup

import (
	"context"
	"database/sql"
	"encoding/base64"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func toBackupRecord(rec plugins.BackupRecord) Record {
	return Record{
		ID: rec.ID, Version: rec.Version, Source: rec.Source, StickerMode: rec.StickerMode,
		Artifact: rec.Artifact, ArtifactDigest: rec.ArtifactDigest, Installed: rec.Installed,
		EnabledIntent: rec.EnabledIntent, Count: rec.Count, Audit: append([]string(nil), rec.Audit...),
	}
}

func fromBackupRecord(rec Record) plugins.BackupRecord {
	return plugins.BackupRecord{
		ID: rec.ID, Version: rec.Version, Source: rec.Source, StickerMode: rec.StickerMode,
		Artifact: rec.Artifact, ArtifactDigest: rec.ArtifactDigest, Installed: rec.Installed,
		EnabledIntent: rec.EnabledIntent, Count: rec.Count, Audit: append([]string(nil), rec.Audit...),
	}
}

func exportP7Records(ctx context.Context, db *storage.DB, instanceID string) ([]Record, error) {
	records, err := plugins.ExportBackupRecords(ctx, db, instanceID)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(records))
	for _, rec := range records {
		out = append(out, toBackupRecord(rec))
	}
	return out, nil
}

func verifyRecord(rec Record) (Record, error) {
	verified, err := plugins.VerifyBackupRecord(fromBackupRecord(rec))
	if err != nil {
		return Record{}, err
	}
	return toBackupRecord(verified), nil
}

func applyRecordTx(ctx context.Context, db *storage.DB, tx *sql.Tx, instanceID, pluginID string, rec *Record) error {
	if rec == nil {
		if plugins.BackupRecordID(pluginID) {
			_, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM module_payloads WHERE instance_id=? AND module_id=? AND record_id=?`), instanceID, MiddlewareID, pluginID)
			return err
		}
		return nil
	}
	data, err := plugins.SanitizedRecordData(fromBackupRecord(*rec))
	if err != nil {
		return err
	}
	payload := storage.ModulePayload{ModuleID: MiddlewareID, RecordID: pluginID, FormatVersion: 1, Data: data}
	payload.SHA256 = storage.ModulePayloadDigest(data)
	if err := storage.ValidateModulePayloads([]storage.ModulePayload{payload}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM module_payloads WHERE instance_id=? AND module_id=? AND record_id=?`), instanceID, MiddlewareID, pluginID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, db.Bind(`INSERT INTO module_payloads(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind) VALUES (?,?,?,?,?,?,0)`), instanceID, MiddlewareID, pluginID, 1, base64.StdEncoding.EncodeToString(data), payload.SHA256)
	return err
}

func PreviewLegacyModules(modules []storage.ModulePayload) error {
	for _, p := range modules {
		if p.ModuleID != MiddlewareID || !plugins.BackupRecordID(p.RecordID) {
			continue
		}
		if _, err := plugins.ParseLegacyBackupRecord(p.RecordID, p.Data); err != nil {
			return err
		}
	}
	return nil
}

func SanitizeLegacyPluginModules(ctx context.Context, db *storage.DB, instanceID string) error {
	return plugins.SanitizeLegacyPluginModules(ctx, db, instanceID)
}

// LegacySection converts legacy modules.json P7 records into a record-only
// plugin section for same-instance restore. Storage/files/assets are absent
// and therefore preserved.
func LegacySection(modules []storage.ModulePayload) (*Section, error) {
	section := &Section{FormatVersion: FormatVersion, Plugins: []Plugin{}}
	for _, p := range modules {
		if p.ModuleID != MiddlewareID || !plugins.BackupRecordID(p.RecordID) {
			continue
		}
		rec, err := plugins.ParseLegacyBackupRecord(p.RecordID, p.Data)
		if err != nil {
			return nil, err
		}
		converted := toBackupRecord(rec)
		section.Plugins = append(section.Plugins, Plugin{
			ID: p.RecordID, Version: converted.Version, Source: converted.Source,
			Record: &converted, PreserveUnbackedData: true,
		})
	}
	return section, nil
}

// ManagedPluginInstalled reports whether pluginID is a currently installed P7
// record (including disabled installations). Malformed managed records fail
// closed.
func ManagedPluginInstalled(ctx context.Context, db *storage.DB, instanceID, pluginID string) (bool, error) {
	return plugins.LegacyRecordInstalled(ctx, db, instanceID, pluginID)
}

func IsManagedPluginRecord(moduleID, recordID string) bool {
	return moduleID == MiddlewareID && plugins.BackupRecordID(recordID)
}

func purgePluginRecordData(ctx context.Context, db *storage.DB, instanceID, pluginID string) error {
	return plugins.PurgeUninstalledRecordData(ctx, db, instanceID, pluginID)
}
