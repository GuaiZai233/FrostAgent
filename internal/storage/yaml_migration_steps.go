package storage

import (
	"context"
	"database/sql"
	"fmt"

	migrationguide "github.com/GuaiZai233/FrostAgent/migrations"
)

func (d *DB) runMigrationStep(ctx context.Context, tx *sql.Tx, step migrationguide.Step, down bool) error {
	switch step.Type {
	case "rename_setting":
		if step.AlsoFrom != "" {
			return d.renameMergedGlobalSetting(ctx, tx, step, down)
		}
		if down {
			step.From, step.To = step.To, step.From
		}
		return d.renameSetting(ctx, tx, step)
	case "delete_setting":
		_, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM settings WHERE scope=? AND (scope='instance' OR instance_id='') AND key=?`), step.Scope, step.Key)
		return err
	case "set_setting_default":
		query := `INSERT INTO settings (scope, instance_id, key, value) VALUES ('global', '', ?, ?)`
		if step.Scope == "instance" {
			// Default every instance that exists at this schema version.
			query = `INSERT INTO settings (scope, instance_id, key, value) SELECT 'instance', id, ?, ? FROM instances WHERE 1=1`
		}
		_, err := tx.ExecContext(ctx, d.Bind(query+` ON CONFLICT (scope, instance_id, key) DO NOTHING`), step.Key, *step.Value)
		return err
	case "sql":
		return d.runMigrationSQL(ctx, tx, step, down)
	case "hook":
		hook := migrationHooks[step.Hook]
		if down {
			return hook.Down(ctx, d, tx)
		}
		return hook.Up(ctx, d, tx)
	default:
		return fmt.Errorf("unsupported migration step type %q", step.Type)
	}
}

func checkControlTokenExtraEnv(ctx context.Context, _ *DB, tx *sql.Tx) error {
	var key string
	err := tx.QueryRowContext(ctx, `SELECT key FROM settings
		WHERE scope='extra_env' AND instance_id='' AND UPPER(key)='CONTROL_TOKEN'
		ORDER BY key LIMIT 1`).Scan(&key)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check extra_env for CONTROL_TOKEN: %w", err)
	}
	return fmt.Errorf("extra_env entry %s collides with the reserved management token setting; rename it in schema v22 before upgrading to v23", key)
}

func (d *DB) renameSetting(ctx context.Context, tx *sql.Tx, step migrationguide.Step) error {
	const sourceFilter = `source.scope=? AND (source.scope='instance' OR source.instance_id='') AND source.key=?`
	const targetMatch = `target.scope=source.scope AND target.instance_id=source.instance_id AND target.key=?`
	const updateKey = `UPDATE settings AS source SET key=? WHERE ` + sourceFilter
	if step.OnConflict == "error" {
		// The primary key rejects any matching target in this scope and instance.
		if _, err := tx.ExecContext(ctx, d.Bind(updateKey), step.To, step.Scope, step.From); err != nil {
			return err
		}
		var remaining bool
		if err := tx.QueryRowContext(ctx, d.Bind(`SELECT EXISTS (SELECT 1 FROM settings AS source WHERE `+sourceFilter+`)`), step.Scope, step.From).Scan(&remaining); err != nil {
			return err
		}
		if remaining {
			return fmt.Errorf("setting %q still exists in scope %q after rename to %q", step.From, step.Scope, step.To)
		}
		return nil
	}
	if step.OnConflict == "overwrite" {
		if _, err := tx.ExecContext(ctx, d.Bind(`UPDATE settings AS target SET value=source.value
			FROM settings AS source WHERE `+sourceFilter+` AND `+targetMatch), step.Scope, step.From, step.To); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, d.Bind(updateKey+` AND NOT EXISTS (SELECT 1 FROM settings AS target WHERE `+targetMatch+`)`),
		step.To, step.Scope, step.From, step.To); err != nil {
		return err
	}
	// Only conflicts remain. keep_target preserves the target row even if its
	// value is empty. overwrite copied the source value to the target above.
	_, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM settings AS source WHERE `+sourceFilter), step.Scope, step.From)
	return err
}

func (d *DB) renameMergedGlobalSetting(ctx context.Context, tx *sql.Tx, step migrationguide.Step, down bool) error {
	const globalSetting = `SELECT value FROM settings WHERE scope='global' AND instance_id='' AND key=?`
	var current, first, second sql.NullString
	if err := tx.QueryRowContext(ctx, d.Bind(`SELECT (`+globalSetting+`), (`+globalSetting+`), (`+globalSetting+`)`),
		step.To, step.From, step.AlsoFrom).Scan(&current, &first, &second); err != nil {
		return err
	}
	if down {
		if !current.Valid {
			return nil
		}
		step.From, step.To = step.To, step.From
		if err := d.renameSetting(ctx, tx, step); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, d.Bind(`INSERT INTO settings (scope, instance_id, key, value) VALUES ('global', '', ?, ?)`), step.AlsoFrom, current.String)
		return requireOneSettingChange(result, err, step.AlsoFrom)
	}

	if current.Valid {
		return fmt.Errorf("target global setting %q already exists", step.To)
	}
	if first.Valid && second.Valid {
		if first.String != second.String {
			return fmt.Errorf("legacy global settings %q and %q have different values", step.From, step.AlsoFrom)
		}
		result, err := tx.ExecContext(ctx, d.Bind(`DELETE FROM settings WHERE scope='global' AND instance_id='' AND key=?`), step.AlsoFrom)
		if err := requireOneSettingChange(result, err, step.AlsoFrom); err != nil {
			return err
		}
	} else if second.Valid {
		step.From = step.AlsoFrom
	}
	return d.renameSetting(ctx, tx, step)
}

func requireOneSettingChange(result sql.Result, err error, key string) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("expected to change one row for global setting %q, changed %d", key, count)
	}
	return nil
}

func (d *DB) runMigrationSQL(ctx context.Context, tx *sql.Tx, step migrationguide.Step, down bool) error {
	dialect, reverseDialect := step.SQLite, step.DownSQLite
	if d.Backend == Postgres {
		dialect, reverseDialect = step.Postgres, step.DownPostgres
	}
	groups := [][]string{step.Statements, dialect}
	if down {
		groups = [][]string{reverseDialect, step.DownStatements}
	}
	for _, statements := range groups {
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}
