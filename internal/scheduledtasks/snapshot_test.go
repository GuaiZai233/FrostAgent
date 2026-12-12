package scheduledtasks

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/google/uuid"
)

func TestExportSnapshotReservesExpandedJSONBeforeRetainingRecords(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			db, _, _ := testDB(t, backend)
			ctx := t.Context()
			errTooLarge := errors.New("synthetic backup budget exceeded")
			readSnapshot := func(limit uint64) (Snapshot, uint64, error) {
				var snapshot Snapshot
				var used uint64
				err := db.ReadSnapshot(ctx, func(view *storage.DB) error {
					var err error
					snapshot, err = ExportSnapshot(ctx, view, fixtureInstance, func(size uint64) error {
						if size > limit-used {
							return errTooLarge
						}
						used += size
						return nil
					})
					return err
				})
				return snapshot, used, err
			}

			empty, used, err := readSnapshot(0)
			if err != nil || used != 0 || empty.Tasks != nil || empty.Runs != nil {
				t.Fatalf("empty export consumed budget or produced rows: %+v, %d, %v", empty, used, err)
			}

			service := New(db, fixtureInstance, nil, nil, func() []ToolOption {
				return []ToolOption{{ID: "synthetic-a"}, {ID: "synthetic-b"}}
			}, nil)
			service.now = func() time.Time { return fixtureTime }
			task := createTask(t, service, taskFixture())
			other := taskFixture()
			other.Kind = KindAgent
			other.Tools = []string{"synthetic-a", "synthetic-b"}
			createTask(t, service, other)
			const output = "<fixture> \"&\"\n雪\t"
			for _, offset := range []time.Duration{2 * time.Minute, time.Minute} {
				if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO scheduled_task_runs
					(instance_id, task_id, id, task_revision, platform, adapter_id, message_type, target_id, scheduled_at, status, output)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), fixtureInstance, task.ID, uuid.NewString(), task.Revision,
					task.Platform, task.AdapterID, task.MessageType, task.TargetID, fixtureTime.Add(offset).UnixMicro(), StatusDelivered, output); err != nil {
					t.Fatal(err)
				}
			}
			if err := service.Delete(ctx, task.ID, task.Revision); err != nil {
				t.Fatal(err)
			}

			full, used, err := readSnapshot(1 << 20)
			if err != nil || len(full.Tasks) != 2 || len(full.Runs) != 2 {
				t.Fatalf("full export lost scheduled tasks or history: %+v, %v", full, err)
			}
			if err := full.Validate(); err != nil {
				t.Fatal(err)
			}
			for _, item := range full.Tasks {
				if item.ID == task.ID && item.DeletedAt == nil {
					t.Fatal("export lost the task tombstone")
				}
			}
			for i, run := range full.Runs {
				if run.TaskID != task.ID || run.Output != output || !run.ScheduledAt.Equal(fixtureTime.Add(time.Duration(i+1)*time.Minute)) {
					t.Fatalf("unexpected run %d: %+v", i, run)
				}
			}
			encoded, err := json.MarshalIndent(full, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			want := uint64(len(encoded) + 1)
			if used != want {
				t.Fatalf("reserved %d bytes, ZIP member needs %d", used, want)
			}

			partial, _, err := readSnapshot(want - 1)
			if !errors.Is(err, errTooLarge) || len(partial.Runs) != 1 {
				t.Fatalf("export retained an over-budget run or lost the budget error: %d runs, %v", len(partial.Runs), err)
			}
			exact, used, err := readSnapshot(want)
			if err != nil || used != want || !reflect.DeepEqual(exact, full) {
				t.Fatalf("exact budget failed to preserve the snapshot: used %d of %d, %v", used, want, err)
			}
		})
	}
}
