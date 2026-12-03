package storage

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestV1CleanupProtectsRetiredNamesWithDifferentKeys(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		for _, test := range []struct{ name, definition, reason string }{
			{"different-primary-key", `id TEXT NOT NULL, instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
				PRIMARY KEY(instance_id,id)`, "primary key"},
			{"missing-foreign-key", `id TEXT PRIMARY KEY, instance_id TEXT NOT NULL`, "foreign keys"},
			{"different-foreign-key-action", `id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE RESTRICT`, "foreign keys"},
		} {
			t.Run(string(backend)+"/"+test.name, func(t *testing.T) {
				_, _, db := compatibilityDatabase(t, backend)
				prepareOldSchema(t, db, 21)
				compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-parent','Synthetic parent','now')`)
				compatibilityExec(t, db, `CREATE TABLE endpoint_ids (`+test.definition+`)`)
				compatibilityExec(t, db, `INSERT INTO endpoint_ids VALUES ('synthetic-extension','synthetic-parent')`)
				err := db.applyMigration(context.Background(), migrations[len(migrations)-1])
				if err == nil || !strings.Contains(err.Error(), "endpoint_ids") || !strings.Contains(err.Error(), test.reason) {
					t.Errorf("unexpected validation result: %v", err)
				}
				var id, parent string
				if err := db.SQL.QueryRow(`SELECT id,instance_id FROM endpoint_ids`).Scan(&id, &parent); err != nil || id != "synthetic-extension" || parent != "synthetic-parent" {
					t.Errorf("extension row changed: (%q, %q), %v", id, parent, err)
				}
				assertCompatibilityVersions(t, db, 21, 21)
			})
		}
	}
}

func TestV1CleanupProtectsPostgresInheritedColumns(t *testing.T) {
	ctx := context.Background()
	_, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	var active string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	external, module := compatibilityModuleSchema(t, config, active+`.extension"Archive`)
	child := compatibilityQualifiedTable(external, "dialogue_history")
	parent := compatibilityQualifiedTable(active, "dialogues")
	compatibilityExec(t, db, `CREATE TABLE `+child+` () INHERITS (`+parent+`)`)
	compatibilityExec(t, db, `INSERT INTO `+child+` (instance_id,position,scene) VALUES ('synthetic-parent',1,'preserve me')`)

	err := db.applyMigration(ctx, migrations[len(migrations)-1])
	if err == nil || !strings.Contains(err.Error(), "dialogues") || !strings.Contains(err.Error(), "dialogue_history") {
		t.Errorf("migration did not identify inheritance dependency: %v", err)
	}
	var payload string
	if err := module.QueryRow(`SELECT scene FROM dialogue_history`).Scan(&payload); err != nil || payload != "preserve me" {
		t.Errorf("inherited value changed: %q, %v", payload, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)

	// A same-name parent in the external schema is independent of the app.
	compatibilityExec(t, db, `DROP TABLE `+child)
	unrelated := compatibilityQualifiedTable(external, "dialogues")
	compatibilityExec(t, db, `CREATE TABLE `+unrelated+` (scene TEXT NOT NULL)`)
	compatibilityExec(t, db, `CREATE TABLE `+child+` () INHERITS (`+unrelated+`)`)
	compatibilityExec(t, db, `INSERT INTO `+child+` VALUES ('preserve me')`)
	if err := db.applyMigration(ctx, migrations[len(migrations)-1]); err != nil {
		t.Fatalf("unrelated inheritance blocked migration: %v", err)
	}
	if err := module.QueryRow(`SELECT scene FROM dialogue_history`).Scan(&payload); err != nil || payload != "preserve me" {
		t.Fatalf("unrelated inherited value changed: %q, %v", payload, err)
	}
	assertCompatibilityVersions(t, db, 22, 22)
}

func TestV1CleanupProtectsPostgresReverseInheritedRetiredTable(t *testing.T) {
	ctx := context.Background()
	_, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	var active string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	external, module := compatibilityModuleSchema(t, config, active+`.module_archive_schema`)
	parent := compatibilityQualifiedTable(external, "module_archive")
	child := compatibilityQualifiedTable(active, "endpoint_ids")
	compatibilityExec(t, db, `CREATE TABLE `+parent+` (id TEXT NOT NULL, instance_id TEXT NOT NULL)`)
	compatibilityExec(t, db, `CREATE TABLE `+child+` () INHERITS (`+parent+`)`)
	compatibilityExec(t, db, `ALTER TABLE `+child+` ADD PRIMARY KEY (id)`)
	compatibilityExec(t, db, `ALTER TABLE `+child+` ADD CONSTRAINT endpoint_ids_instance FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE`)
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-parent','Synthetic parent','now')`)
	compatibilityExec(t, db, `INSERT INTO `+child+` VALUES ('synthetic-extension','synthetic-parent')`)

	err := db.applyMigration(ctx, migrations[len(migrations)-1])
	if err == nil || !strings.Contains(err.Error(), "module_archive") || !strings.Contains(err.Error(), "endpoint_ids") {
		t.Fatalf("migration did not identify reverse inheritance dependency: %v", err)
	}
	var id, parentID string
	if err := module.QueryRow(`SELECT id,instance_id FROM `+parent).Scan(&id, &parentID); err != nil || id != "synthetic-extension" || parentID != "synthetic-parent" {
		t.Errorf("inherited row changed: (%q, %q), %v", id, parentID, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)
}

func TestV1CleanupRejectsRetiredColumnCheckConstraint(t *testing.T) {
	ctx := context.Background()
	_, _, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-parent','Synthetic parent','now')`)
	compatibilityExec(t, db, `ALTER TABLE dialogues ADD CONSTRAINT dialogues_retired_check CHECK (scene <> '' OR preferred <> '')`)
	compatibilityExec(t, db, `INSERT INTO dialogues(instance_id,position,id,scene,relation,user_text,preferred) VALUES ('synthetic-parent',1,'synthetic-dialogue','keep me','','question','')`)
	before := compatibilityPostgresSchemaSnapshot(t, db.SQL)
	if err := db.applyMigration(ctx, migrations[len(migrations)-1]); err == nil || !strings.Contains(err.Error(), "dialogues_retired_check") {
		t.Fatalf("migration accepted retired-column constraint: %v", err)
	}
	if after := compatibilityPostgresSchemaSnapshot(t, db.SQL); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected cleanup changed data, constraint or compatibility metadata")
	}
	var scene string
	if err := db.SQL.QueryRow(`SELECT scene FROM dialogues WHERE id='synthetic-dialogue'`).Scan(&scene); err != nil || scene != "keep me" {
		t.Errorf("retired-column data changed: %q, %v", scene, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)
}
