package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestModulePayloadRoundTripAndWriteProtection(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			root, config, db := compatibilityDatabase(t, backend)
			ctx := context.Background()
			for _, id := range []string{"synthetic-a", "synthetic-b", "synthetic-restored"} {
				compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES (?,?, 'now')`, id, id)
			}
			data := []byte{0, 255, 128, '{', 'x', '}', 0}
			p := ModulePayload{ModuleID: "future.module", RecordID: "record/one", FormatVersion: 2, Data: data, SHA256: ModulePayloadDigest(data)}
			for _, id := range []string{"synthetic-a", "synthetic-b"} {
				if err := db.SaveModulePayload(ctx, id, p, nil); err != nil {
					t.Fatal(err)
				}
			}
			stale := p
			stale.FormatVersion = 1
			old := stale.Revision()
			if err := db.SaveModulePayload(ctx, "synthetic-a", stale, &old); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("old writer replaced newer format: %v", err)
			}
			future := p.Revision()
			if err := db.SaveModulePayload(ctx, "synthetic-a", stale, &future); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("format downgrade accepted: %v", err)
			}
			if err := db.DeleteModulePayload(ctx, "synthetic-a", p.ModuleID, p.RecordID, old); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("old writer deleted newer format: %v", err)
			}
			if err := db.RestoreModulePayloads(ctx, "synthetic-restored", []ModulePayload{p}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveModulePayload(ctx, "synthetic-restored", p, &future); err != nil {
				t.Fatal(err)
			}
			compatibilityExec(t, db, `UPDATE schema_meta SET version=?,min_compatible_version=22`, SchemaVersion+1)
			compatibilityClose(t, db)
			db, err := OpenWithConfig(ctx, root, config)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, id := range []string{"synthetic-a", "synthetic-b", "synthetic-restored"} {
				records, err := db.ModulePayloads(ctx, id)
				if err != nil || len(records) != 1 || !bytes.Equal(records[0].Data, data) || records[0].RequiresRebind != (id == "synthetic-restored") {
					t.Fatalf("payload changed after restart: %+v %v", records, err)
				}
			}
			if err := db.RequireNativeSchema(ctx, "export"); err != nil {
				t.Fatalf("valid future module blocked: %v", err)
			}
			if err := db.PrepareDeletion(ctx, "synthetic-a", 1); err != nil {
				t.Fatal(err)
			}
			if err := db.ConfirmDeletion(ctx, "synthetic-a"); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ModulePayloads(ctx, "synthetic-a")
			if err != nil || len(rows) != 0 {
				t.Fatalf("orphan payload after deletion: %v", err)
			}
			rows, err = db.ModulePayloads(ctx, "synthetic-b")
			if err != nil || len(rows) != 1 {
				t.Fatalf("cross-instance deletion: %v", err)
			}
			rows, err = db.ModulePayloads(ctx, "synthetic-restored")
			if err != nil || len(rows) != 1 || !rows[0].RequiresRebind {
				t.Fatalf("restored payload state changed: %v", err)
			}
			restoredRevision := rows[0].Revision()
			if err := db.RebindModulePayload(ctx, "synthetic-restored", p.ModuleID, p.RecordID, ModulePayloadRevision{FormatVersion: old.FormatVersion, SHA256: old.SHA256, RequiresRebind: true}); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("unknown format rebound: %v", err)
			}
			if err := db.RebindModulePayload(ctx, "synthetic-restored", p.ModuleID, p.RecordID, restoredRevision); err != nil {
				t.Fatal(err)
			}
			rows, err = db.ModulePayloads(ctx, "synthetic-restored")
			if err != nil || len(rows) != 1 || rows[0].RequiresRebind {
				t.Fatalf("explicit binding did not persist: %v", err)
			}
			upgraded := p
			upgraded.FormatVersion = 3
			upgraded.Data = []byte("new module revision")
			upgraded.SHA256 = ModulePayloadDigest(upgraded.Data)
			if err := db.SaveModulePayload(ctx, "synthetic-b", upgraded, &future); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveModulePayload(ctx, "synthetic-b", p, &future); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("stale revision overwrote upgrade: %v", err)
			}
			if err := db.DeleteModulePayload(ctx, "synthetic-b", upgraded.ModuleID, upgraded.RecordID, upgraded.Revision()); err != nil {
				t.Fatal(err)
			}
			rows, err = db.ModulePayloads(ctx, "synthetic-b")
			if err != nil || len(rows) != 0 {
				t.Fatal("explicit module retirement failed")
			}
		})
	}
}

func TestModulePayloadRebindCASIncludesBindingState(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			_, config, db := compatibilityDatabase(t, backend)
			ctx := context.Background()
			writer := db
			if backend == Postgres {
				conn, err := sql.Open("pgx", config.DSN)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				writer = &DB{SQL: conn, Backend: Postgres}
			}
			const instanceID = "synthetic-rebind"
			compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES (?, 'Rebind','now')`, instanceID)
			p := ModulePayload{ModuleID: "future.module", RecordID: "record", FormatVersion: 1, Data: []byte("opaque")}
			p.SHA256 = ModulePayloadDigest(p.Data)
			if err := db.SaveModulePayload(ctx, instanceID, p, nil); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ModulePayloads(ctx, instanceID)
			if err != nil || len(rows) != 1 || rows[0].RequiresRebind {
				t.Fatalf("initial binding state: %v", err)
			}
			stale := rows[0].Revision()
			p.RequiresRebind = true
			if err := writer.SaveModulePayload(ctx, instanceID, p, &stale); err != nil {
				t.Fatal(err)
			}
			if err := db.RebindModulePayload(ctx, instanceID, p.ModuleID, p.RecordID, stale); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("stale binding revision accepted: %v", err)
			}
			rows, err = db.ModulePayloads(ctx, instanceID)
			if err != nil || len(rows) != 1 || !rows[0].RequiresRebind {
				t.Fatalf("stale rebind changed binding state: %v", err)
			}
			if err := db.RebindModulePayload(ctx, instanceID, p.ModuleID, p.RecordID, rows[0].Revision()); err != nil {
				t.Fatalf("rebind with current state: %v", err)
			}
			// The original revision describes the now-bound record again.
			if err := db.RebindModulePayload(ctx, instanceID, p.ModuleID, p.RecordID, stale); err != nil {
				t.Fatalf("rebind of already-bound record: %v", err)
			}
		})
	}
}

func TestModulePayloadBoundsAndInsertOnly(t *testing.T) {
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-a','A','now')`)
	p := ModulePayload{ModuleID: "future.plugin", RecordID: "record", FormatVersion: 1, Data: []byte("original")}
	p.SHA256 = ModulePayloadDigest(p.Data)
	if err := db.SaveModulePayload(context.Background(), "synthetic-a", p, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveModulePayload(context.Background(), "synthetic-a", p, nil); !errors.Is(err, ErrModulePayloadConflict) {
		t.Fatal("insert overwrote existing record")
	}
	if err := db.RestoreModulePayloads(context.Background(), "synthetic-a", []ModulePayload{p}); err == nil {
		t.Fatal("restore accepted occupied target")
	}
	if err := ValidateModulePayloads(make([]ModulePayload, MaxModulePayloadRecords+1)); err == nil {
		t.Fatal("record limit ignored")
	}
	p.Data = make([]byte, MaxModulePayloadBytes+1)
	p.SHA256 = ModulePayloadDigest(p.Data)
	if err := ValidateModulePayloads([]ModulePayload{p}); err == nil {
		t.Fatal("record byte limit ignored")
	}
	// Bound the write path too, so ordinary modules cannot accumulate a
	// database which the protocol's own exporter cannot transport.
	compatibilityExec(t, db, `WITH RECURSIVE records(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM records WHERE n<9999)
		INSERT INTO module_payloads(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind)
		SELECT 'synthetic-a','future.quota',CAST(n AS TEXT),1,'',?,0 FROM records`, ModulePayloadDigest(nil))
	p.RecordID = "over-quota"
	p.Data = nil
	p.SHA256 = ModulePayloadDigest(nil)
	if err := db.SaveModulePayload(context.Background(), "synthetic-a", p, nil); err == nil {
		t.Fatal("record quota ignored on write")
	}
}

func TestModulePayloadPostgresConcurrentWrites(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing int
		restore  bool
		wantErr  string
	}{
		{"last quota slot", MaxModulePayloadRecords - 1, false, "module payload exceeds size limit"},
		{"restore after save", 0, true, "module restore requires an empty target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, config, db := compatibilityDatabase(t, Postgres)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			const instanceID = "synthetic-a"
			compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES (?, 'A','now')`, instanceID)
			compatibilityExec(t, db, `INSERT INTO module_payloads
				(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind)
				SELECT ?, 'future.module', CAST(n AS TEXT), 1, '', ?, 0 FROM generate_series(1,CAST(? AS integer)) AS n`,
				instanceID, ModulePayloadDigest(nil), tc.existing)

			// Use independent sessions to test the write invariant independently
			// of FrostAgent's single-connection pool and process lease.
			var writers [2]*DB
			var pids [2]int
			for i := range writers {
				conn, err := sql.Open("pgx", config.DSN)
				if err != nil {
					t.Fatal(err)
				}
				conn.SetMaxOpenConns(1)
				t.Cleanup(func() { conn.Close() })
				if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pids[i]); err != nil {
					t.Fatal(err)
				}
				writers[i] = &DB{SQL: conn, Backend: Postgres}
			}
			barrier, err := db.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer barrier.Rollback()
			// Allow quota reads and pause writes, so an unlocked implementation
			// deterministically lets both sessions observe the same initial state.
			if _, err := barrier.ExecContext(ctx, `LOCK TABLE module_payloads IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			waitForBlocked := func(pid int) {
				t.Helper()
				for {
					var blocked bool
					if err := barrier.QueryRowContext(ctx, `SELECT cardinality(pg_blocking_pids($1)) > 0`, pid).Scan(&blocked); err != nil {
						t.Fatalf("wait for writer %d: %v", pid, err)
					}
					if blocked {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatalf("writer %d did not block: %v", pid, ctx.Err())
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			first := ModulePayload{ModuleID: "future.module", RecordID: "first", FormatVersion: 1, SHA256: ModulePayloadDigest(nil)}
			second := first
			second.RecordID = "second"
			firstResult, secondResult := make(chan error, 1), make(chan error, 1)
			go func() { firstResult <- writers[0].SaveModulePayload(ctx, instanceID, first, nil) }()
			waitForBlocked(pids[0])
			go func() {
				if tc.restore {
					secondResult <- writers[1].RestoreModulePayloads(ctx, instanceID, []ModulePayload{second})
					return
				}
				secondResult <- writers[1].SaveModulePayload(ctx, instanceID, second, nil)
			}()
			waitForBlocked(pids[1])
			if err := barrier.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-firstResult; err != nil {
				t.Fatalf("first save: %v", err)
			}
			if err := <-secondResult; err == nil || err.Error() != tc.wantErr {
				t.Fatalf("second write: got %v, want %q", err, tc.wantErr)
			}
			var count int
			if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM module_payloads`).Scan(&count); err != nil || count != tc.existing+1 {
				t.Fatalf("unexpected module record count: %d, %v", count, err)
			}
		})
	}
}

func TestModulePayloadFilteredReadsIsolateDamage(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			_, _, db := compatibilityDatabase(t, backend)
			ctx := context.Background()
			for _, id := range []string{"synthetic-a", "synthetic-b", "synthetic-restored"} {
				compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES (?,?, 'now')`, id, id)
			}
			target := ModulePayload{ModuleID: "future.target", RecordID: "one", FormatVersion: 2, Data: []byte("target")}
			target.SHA256 = ModulePayloadDigest(target.Data)
			if err := db.SaveModulePayload(ctx, "synthetic-a", target, nil); err != nil {
				t.Fatal(err)
			}
			other := target
			other.Data = []byte("other instance")
			other.SHA256 = ModulePayloadDigest(other.Data)
			if err := db.SaveModulePayload(ctx, "synthetic-b", other, nil); err != nil {
				t.Fatal(err)
			}
			damaged := base64.StdEncoding.EncodeToString([]byte("tampered"))
			for _, row := range []struct{ instance, module, record string }{
				{"synthetic-a", "future.other", "bad"},
				{"synthetic-b", "future.target", "bad"},
			} {
				compatibilityExec(t, db, `INSERT INTO module_payloads(instance_id,module_id,record_id,format_version,payload_base64,sha256,requires_rebind) VALUES (?,?,?,1,?,?,0)`, row.instance, row.module, row.record, damaged, ModulePayloadDigest([]byte("expected")))
			}
			rows, err := db.ModulePayloadsByModule(ctx, "synthetic-a", "future.target")
			if err != nil || len(rows) != 1 || rows[0].RecordID != "one" || !bytes.Equal(rows[0].Data, target.Data) {
				t.Fatalf("filtered module read: %+v %v", rows, err)
			}
			one, found, err := db.ModulePayloadByID(ctx, "synthetic-a", "future.target", "one")
			if err != nil || !found || one.RecordID != "one" || !bytes.Equal(one.Data, target.Data) || one.FormatVersion != 2 {
				t.Fatalf("filtered record read: %+v %t %v", one, found, err)
			}
			if _, found, err := db.ModulePayloadByID(ctx, "synthetic-a", "future.target", "missing"); err != nil || found {
				t.Fatalf("missing record read: found=%t err=%v", found, err)
			}
			if _, err := db.ModulePayloadsByModule(ctx, "synthetic-a", "future.other"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("damaged target module read = %v", err)
			}
			if _, _, err := db.ModulePayloadByID(ctx, "synthetic-a", "future.other", "bad"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("damaged target record read = %v", err)
			}
			if _, err := db.ModulePayloads(ctx, "synthetic-a"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("full strict read = %v", err)
			}
			if _, err := db.ModulePayloadsByModule(ctx, "synthetic-b", "future.target"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("other instance damage not visible to its module read = %v", err)
			}
			if err := db.RestoreModulePayloads(ctx, "synthetic-restored", []ModulePayload{target}); err != nil {
				t.Fatal(err)
			}
			restored, found, err := db.ModulePayloadByID(ctx, "synthetic-restored", "future.target", "one")
			if err != nil || !found || !restored.RequiresRebind {
				t.Fatalf("restored record binding state: %+v %t %v", restored, found, err)
			}
			upgraded := target
			upgraded.FormatVersion = 3
			upgraded.Data = []byte("updated")
			upgraded.SHA256 = ModulePayloadDigest(upgraded.Data)
			revision := rows[0].Revision()
			if err := db.SaveModulePayload(ctx, "synthetic-a", upgraded, &revision); err != nil {
				t.Fatalf("CAS update from filtered revision: %v", err)
			}
			if err := db.SaveModulePayload(ctx, "synthetic-a", target, &revision); !errors.Is(err, ErrModulePayloadConflict) {
				t.Fatalf("stale filtered revision accepted: %v", err)
			}
		})
	}
}

func TestModulePayloadValidationAndRestoreRollback(t *testing.T) {
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-a','A','now')`)
	p := ModulePayload{ModuleID: "future.module", RecordID: "one", FormatVersion: 1, Data: []byte("opaque")}
	p.SHA256 = ModulePayloadDigest(p.Data)
	for _, mutate := range []func(*ModulePayload){func(p *ModulePayload) { p.SHA256 = "broken" }, func(p *ModulePayload) { p.ModuleID = "" }, func(p *ModulePayload) { p.FormatVersion = 0 }} {
		bad := p
		mutate(&bad)
		if err := ValidateModulePayloads([]ModulePayload{bad}); err == nil {
			t.Fatal("invalid payload accepted")
		}
	}
	if err := ValidateModulePayloads([]ModulePayload{p, p}); err == nil {
		t.Fatal("duplicate payload accepted")
	}
	compatibilityExec(t, db, `CREATE TRIGGER reject_payload BEFORE INSERT ON module_payloads WHEN NEW.record_id='two' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	second := p
	second.RecordID = "two"
	if err := db.RestoreModulePayloads(context.Background(), "synthetic-a", []ModulePayload{p, second}); err == nil {
		t.Fatal("failed restore succeeded")
	}
	rows, err := db.ModulePayloads(context.Background(), "synthetic-a")
	if err != nil || len(rows) != 0 {
		t.Fatal("partial payload restore remained")
	}
}
