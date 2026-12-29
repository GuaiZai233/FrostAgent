package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type restoreFaultConnection struct {
	storage.SQLConnection
	beforeWrite func(context.Context) error
}

func (c restoreFaultConnection) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if opts == nil || !opts.ReadOnly {
		if err := c.beforeWrite(ctx); err != nil {
			return nil, err
		}
	}
	return c.SQLConnection.BeginTx(ctx, opts)
}

func assertRestoreFailureLeavesCatalog(t *testing.T, m *Manager) {
	t.Helper()
	ctx := context.Background()
	const (
		targetName       = "Failed Restore"
		importedEndpoint = "imported-provider"
		importedModel    = "imported-model"
	)
	source, err := m.Create("Rollback Source")
	if err != nil || source.Error != "" {
		t.Fatalf("create source: %+v, %v", source, err)
	}
	payload := storage.ModulePayload{ModuleID: "future.rollback", RecordID: "one", FormatVersion: 3, Data: []byte("preserved opaque data")}
	payload.SHA256 = storage.ModulePayloadDigest(payload.Data)
	if err := m.db.SaveModulePayload(ctx, source.ID, payload, nil); err != nil {
		t.Fatal(err)
	}
	catalog := modelrouter.NewSQL(m.db, "")
	shared := catalog.Draft()
	shared.Endpoints = []modelrouter.Endpoint{{ID: "existing-provider", DisplayName: "Existing Provider", BaseURL: "https://existing.invalid/v1", Enabled: true}}
	shared.Models = []modelrouter.Model{{ID: "existing-model", DisplayName: "Existing Model", EndpointID: "existing-provider", UpstreamModel: "synthetic-model", Enabled: true}}
	if err := catalog.SaveDraft(shared); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.SetDraftEndpointSecret("existing-provider", "synthetic-existing-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	routes := modelrouter.NewSQL(m.db, source.ID)
	bound := routes.Draft()
	bound.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "existing-model"}
	if err := routes.SaveDraft(bound); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Publish(); err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	bound.Endpoints = []modelrouter.Endpoint{{ID: importedEndpoint, DisplayName: "Imported Provider", BaseURL: "https://imported.invalid/v1", Enabled: true}}
	bound.Models = []modelrouter.Model{{ID: importedModel, DisplayName: "Imported Model", EndpointID: importedEndpoint, UpstreamModel: "synthetic-model", Enabled: true}}
	bound.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: importedModel}
	archive = rewriteBackupMember(t, archive, "setting.json", func(settings map[string]any) {
		settings["model_router"] = bound
	})
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatalf("decode rollback fixture: %v", err)
	}
	impact, err := backup.PreviewRestore(ctx, m.db, decoded)
	if err != nil || impact.EndpointsAdded != 1 || impact.ModelsAdded != 1 {
		t.Fatalf("preview rollback fixture: %+v, %v", impact, err)
	}
	before, err := catalog.ActiveChecked()
	if err != nil {
		t.Fatal(err)
	}
	instancesBefore, _, err := m.db.LoadInstances(ctx)
	if err != nil {
		t.Fatal(err)
	}

	sqlConn := m.db.SQL
	defer func() { m.db.SQL = sqlConn }()
	injected := errors.New("synthetic restore transaction failure after settings import")
	var targetID string
	restoredPayload := payload
	restoredPayload.RequiresRebind = true
	m.db.SQL = restoreFaultConnection{SQLConnection: sqlConn, beforeWrite: func(ctx context.Context) error {
		if targetID != "" {
			return nil // Allow cleanup to write after the one-shot failure.
		}
		// The memory import opens the next write transaction after settings
		// commits. Probe the committed catalog without counting transactions.
		var revision int64
		err := sqlConn.QueryRowContext(ctx, m.db.Bind(`SELECT revision FROM provider_revision WHERE id = 1 AND EXISTS (
			SELECT 1 FROM provider_models m JOIN provider_endpoints e ON e.id = m.endpoint_id WHERE m.id = ? AND e.id = ?
		)`), importedModel, importedEndpoint).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read imported catalog: %w", err)
		}
		if err := sqlConn.QueryRowContext(ctx, m.db.Bind(`SELECT id FROM instances WHERE name = ?`), targetName).Scan(&targetID); err != nil {
			return fmt.Errorf("read restore target: %w", err)
		}
		if revision != before.Revision+1 {
			return fmt.Errorf("unexpected committed catalog revision %d after import, previous %d", revision, before.Revision)
		}
		modules, err := m.db.ModulePayloads(ctx, targetID)
		if err != nil || !reflect.DeepEqual(modules, []storage.ModulePayload{restoredPayload}) {
			return fmt.Errorf("restored module payload missing before fault: %+v, %v", modules, err)
		}
		if dir, err := os.Stat(m.dir(targetID)); err != nil || !dir.IsDir() {
			return fmt.Errorf("restore target directory missing before fault: %v", err)
		}
		return injected
	}}

	for attempt := 0; attempt < 2; attempt++ {
		targetID = ""
		if _, err := m.RestoreInstanceZIP(targetName, archive); !errors.Is(err, injected) || targetID == "" {
			t.Fatalf("attempt %d did not reach the post-import SQL fault: %v", attempt, err)
		}
		list, _ := m.List()
		if len(list) != 1 || list[0].ID != source.ID {
			t.Errorf("attempt %d left a restored instance in the manager: %+v", attempt, list)
		}
		instances, _, err := m.db.LoadInstances(ctx)
		if err != nil || !reflect.DeepEqual(instances, instancesBefore) {
			t.Errorf("attempt %d changed persisted instance rows: %+v, %v", attempt, instances, err)
		}
		modules, err := m.db.ModulePayloads(ctx, targetID)
		if err != nil || len(modules) != 0 {
			t.Errorf("attempt %d left restored module rows: %+v, %v", attempt, modules, err)
		}
		modules, err = m.db.ModulePayloads(ctx, source.ID)
		if err != nil || !reflect.DeepEqual(modules, []storage.ModulePayload{payload}) {
			t.Errorf("attempt %d changed source module rows: %+v, %v", attempt, modules, err)
		}
		if _, err := os.Lstat(m.dir(targetID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("attempt %d did not remove the restore target directory: %v", attempt, err)
		}
		current, err := catalog.ActiveChecked()
		if err != nil || !reflect.DeepEqual(current, before) {
			t.Errorf("attempt %d changed shared catalog: %+v, %v", attempt, current, err)
		}
		var key string
		if err := m.db.SQL.QueryRow(m.db.Bind(`SELECT secret FROM provider_secrets WHERE ref = ?`), "endpoint/existing-provider").Scan(&key); err != nil || key != "synthetic-existing-key" {
			t.Fatalf("attempt %d changed existing credential: %v", attempt, err)
		}
		resolved, routeErr := routes.Resolve(modelrouter.WorkloadDialogue, modelrouter.Scope{})
		if routeErr != nil || resolved.EndpointID != "existing-provider" {
			t.Fatalf("attempt %d changed other instance route: %+v, %v", attempt, resolved, routeErr)
		}
	}
}

func TestSQLiteRestoreFailureRollsBackSharedCatalog(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	assertRestoreFailureLeavesCatalog(t, m)
}

func TestPostgresRestoreFailureRollsBackSharedCatalog(t *testing.T) {
	assertRestoreFailureLeavesCatalog(t, postgresRestoreManager(t))
}

func postgresRestoreConfig(t *testing.T) storage.Config {
	t.Helper()
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("fa_restore_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return storage.Config{Backend: storage.Postgres, DSN: parsed.String()}
}

func postgresRestoreManager(t *testing.T) *Manager {
	t.Helper()
	root := t.TempDir()
	db, err := storage.OpenWithConfig(context.Background(), root, postgresRestoreConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewDatabaseWithDB(root, db)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}
