package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

func (d *DB) PrepareDeletion(ctx context.Context, instanceID string, backupVersion int) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.requireDeletionSchema(ctx, tx, "prepare instance deletion"); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, d.Bind(`UPDATE instances SET enabled = 0, deleting = 1 WHERE id = ? AND deleting = 0`), instanceID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf("instance is missing or already pending deletion")
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`INSERT INTO pending_deletions(instance_id, prepared_at, backup_version)
		VALUES (?, ?, ?)`), instanceID, time.Now().UTC().Format(time.RFC3339Nano), backupVersion); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) CancelDeletion(ctx context.Context, instanceID string) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM pending_deletions WHERE instance_id = ?`), instanceID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`UPDATE instances SET deleting = 0, enabled = 0 WHERE id = ?`), instanceID); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmDeletion removes SQL-owned instance data after the caller has staged
// its filesystem directory for rollback. A missing pending marker is fatal.
func (d *DB) ConfirmDeletion(ctx context.Context, instanceID string) error {
	if err := d.RequireNativeSchemaForDeletion(ctx, "confirm instance deletion"); err != nil {
		return err
	}
	state := d.SkillState(instanceID)
	state.Mu.Lock()
	defer state.Mu.Unlock()
	state.Generation++ // Also invalidates snapshots if a commit outcome is uncertain.
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := d.requireDeletionSchema(ctx, tx, "confirm instance deletion"); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, d.Bind(`SELECT backup_version FROM pending_deletions WHERE instance_id = ?`), instanceID).Scan(&version); err != nil {
		return err
	}
	if err := d.dropPluginStorageForInstance(ctx, tx, instanceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM settings WHERE scope IN ('instance', 'token_usage') AND instance_id = ?`), instanceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM security_audit WHERE instance_id = ?`), instanceID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM instances WHERE id = ? AND deleting = 1`), instanceID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// dropPluginStorageForInstance removes the built-in plugin storage metadata and
// every physically isolated table owned by this instance. It runs inside the
// instance deletion transaction so a staged filesystem rollback cannot leave
// half-dropped storage behind.
func (d *DB) dropPluginStorageForInstance(ctx context.Context, tx *sql.Tx, instanceID string) error {
	tables, err := d.schemaTables(ctx, tx, "")
	if err != nil {
		return err
	}
	existing := make(map[string]bool, len(tables))
	for _, table := range tables {
		existing[table] = true
	}
	lookup := func(name string) (string, bool) {
		if existing[name] {
			return name, true
		}
		if d.Backend == SQLite {
			for table := range existing {
				if strings.EqualFold(table, name) {
					return table, true
				}
			}
		}
		return "", false
	}
	catalog, hasCatalog := lookup(PluginStorageTablesTable)
	var dropTables []string
	if hasCatalog {
		// Refuse to operate on a similarly named foreign table with a wrong layout.
		for name, layout := range pluginStorageMetadataLayouts {
			actual, ok := lookup(name)
			if !ok {
				return fmt.Errorf("plugin storage metadata table %q is missing", name)
			}
			if _, err := d.matchColumns(ctx, tx, actual, layout); err != nil {
				return fmt.Errorf("plugin storage metadata table %q has an unrecognized layout: %w", actual, err)
			}
		}
		rows, err := tx.QueryContext(ctx, d.Bind(`SELECT instance_id, plugin_id, logical_name, physical_name FROM `+quoteSchemaIdentifier(catalog)+` WHERE instance_id = ? ORDER BY plugin_id, logical_name`), instanceID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var instance, plugin, logical, stored string
			if err := rows.Scan(&instance, &plugin, &logical, &stored); err != nil {
				rows.Close()
				return err
			}
			if instance != instanceID || plugin == "" || !validPluginStorageLogicalName(logical) {
				rows.Close()
				return errors.New("plugin storage catalog contains an invalid owner or logical table name")
			}
			expected := PluginStoragePhysicalTable(instance, plugin, logical)
			if stored != expected {
				rows.Close()
				return fmt.Errorf("plugin storage catalog physical name %q does not match verified name %q", stored, expected)
			}
			dropTables = append(dropTables, expected)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	resourceTables := make(map[string]string, len(pluginStorageResourceLayouts))
	for name, layout := range pluginStorageResourceLayouts {
		actual, ok := lookup(name)
		if !ok {
			continue
		}
		if _, err := d.matchColumns(ctx, tx, actual, layout); err != nil {
			return fmt.Errorf("plugin resource metadata table %q has an unrecognized layout: %w", actual, err)
		}
		resourceTables[name] = actual
	}
	for _, table := range dropTables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoteSchemaIdentifier(table)); err != nil {
			return err
		}
	}
	for _, actual := range resourceTables {
		if _, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM `+quoteSchemaIdentifier(actual)+` WHERE instance_id = ?`), instanceID); err != nil {
			return err
		}
	}
	if hasCatalog {
		for name := range pluginStorageMetadataLayouts {
			actual, _ := lookup(name)
			if actual == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM `+quoteSchemaIdentifier(actual)+` WHERE instance_id = ?`), instanceID); err != nil {
				return err
			}
		}
	}
	return nil
}
