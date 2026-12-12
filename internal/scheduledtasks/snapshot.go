package scheduledtasks

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/google/uuid"
)

const (
	// SchemaVersion is the first database schema with native scheduling.
	SchemaVersion   = 24
	snapshotVersion = 1
)

type Snapshot struct {
	Version int            `json:"version"`
	Tasks   []SnapshotTask `json:"tasks"`
	Runs    []SnapshotRun  `json:"runs"`
}

type SnapshotTask struct {
	Task
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

type SnapshotRun struct {
	Run
	TaskID      string `json:"task_id"`
	Revision    int64  `json:"revision"`
	Platform    string `json:"platform"`
	AdapterID   string `json:"adapter_id,omitempty"`
	MessageType string `json:"message_type"`
	TargetID    string `json:"target_id"`
}

type snapshotScanner func(...any) error

func (f snapshotScanner) Scan(values ...any) error { return f(values...) }

// ExportSnapshot reads from the same SQL snapshot as the rest of the instance ZIP.
// It reserves the expanded JSON size before retaining each record. Empty
// snapshots are omitted from the ZIP and consume no budget.
func ExportSnapshot(ctx context.Context, db *storage.DB, instanceID string, reserve func(uint64) error) (Snapshot, error) {
	result := Snapshot{Version: snapshotVersion}
	envelope, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return result, err
	}
	var recordJSON bytes.Buffer
	encoder := json.NewEncoder(&recordJSON)
	encoder.SetIndent("    ", "  ")
	reserveRecord := func(record any) error {
		recordJSON.Reset()
		if err := encoder.Encode(record); err != nil {
			return err
		}
		// The first line needs four spaces. The first record in an array
		// replaces null with [\n and \n  ] (+2 bytes), while later records
		// add a comma and newline (+2 bytes). Encode adds a trailing newline
		// of its own that is not part of the budget for this record.
		size := uint64(recordJSON.Len() - 1 + 4 + 2)
		if len(result.Tasks) == 0 && len(result.Runs) == 0 {
			size += uint64(len(envelope) + 1) // Include the final newline.
		}
		return reserve(size)
	}
	rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT `+taskColumns+`, deleted_at
		FROM scheduled_tasks WHERE instance_id=? ORDER BY id`), instanceID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var deleted sql.NullInt64
		task, err := readTask(snapshotScanner(func(values ...any) error { return rows.Scan(append(values, &deleted)...) }))
		if err != nil {
			return result, err
		}
		item := SnapshotTask{Task: task, DeletedAt: readInstant(deleted)}
		if err := reserveRecord(item); err != nil {
			return result, err
		}
		result.Tasks = append(result.Tasks, item)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if err := rows.Close(); err != nil {
		return result, err
	}
	rows, err = db.SQL.QueryContext(ctx, db.Bind(`SELECT `+runColumns+`, task_id, task_revision, platform, adapter_id, message_type, target_id
		FROM scheduled_task_runs WHERE instance_id=? ORDER BY task_id, scheduled_at`), instanceID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item SnapshotRun
		item.Run, err = readRun(snapshotScanner(func(values ...any) error {
			return rows.Scan(append(values, &item.TaskID, &item.Revision, &item.Platform, &item.AdapterID, &item.MessageType, &item.TargetID)...)
		}))
		if err != nil {
			return result, err
		}
		if err := reserveRecord(item); err != nil {
			return result, err
		}
		result.Runs = append(result.Runs, item)
	}
	return result, rows.Err()
}

func (s Snapshot) Validate() error {
	if s.Version != snapshotVersion {
		return errors.New("unsupported scheduled task snapshot version")
	}
	tasks := make(map[string]int64, len(s.Tasks))
	for _, item := range s.Tasks {
		if item.Revision < 1 || !snapshotID(item.ID) || tasks[item.ID] != 0 || item.CreatedAt == nil || item.UpdatedAt == nil ||
			(item.NextRunAt != nil && !item.Enabled) || (item.DeletedAt != nil && item.Enabled) {
			return errors.New("invalid or duplicate task in scheduled task snapshot")
		}
		tasks[item.ID] = item.Revision
		// Tool selections may be temporarily unavailable or revoked; we
		// restore disabled tasks and validate live approvals only on edit/run.
		validator := Service{tools: func() []ToolOption {
			options := make([]ToolOption, 0, len(item.Tools))
			for _, tool := range item.Tools {
				options = append(options, ToolOption{ID: tool})
			}
			return options
		}}
		if _, err := validator.validate(&item.Task, *item.CreatedAt); err != nil {
			return err
		}
	}
	seenID := make(map[string]bool, len(s.Runs))
	seenTime := make(map[struct {
		task string
		at   int64
	}]bool, len(s.Runs))
	for _, item := range s.Runs {
		idKey := item.TaskID + "/" + item.ID
		timeKey := struct {
			task string
			at   int64
		}{item.TaskID, item.ScheduledAt.UnixMicro()}
		target, err := strconv.ParseInt(item.TargetID, 10, 64)
		if !snapshotID(item.ID) || seenID[idKey] || seenTime[timeKey] || item.Revision < 1 || item.Revision > tasks[item.TaskID] || item.ScheduledAt.IsZero() ||
			err != nil || target <= 0 || strconv.FormatInt(target, 10) != item.TargetID ||
			(item.Platform != "qq" && item.Platform != "onebot") || (item.AdapterID != "" && item.AdapterID != "onebot") ||
			(item.MessageType != "group" && item.MessageType != "private") ||
			item.Usage < 0 || item.Usage > 2_147_483_647 || !validText(item.Output, maxOutputBytes, true) ||
			!validText(item.Error, maxMetadataBytes, false) || !validText(item.Model, maxMetadataBytes, false) {
			return errors.New("invalid or duplicate run in scheduled task snapshot")
		}
		seenID[idKey], seenTime[timeKey] = true, true
		switch item.Status {
		case StatusRunning, StatusSending, StatusDelivered, StatusSilent, StatusFailed, StatusMissed, StatusUnknown, StatusCanceled:
		default:
			return errors.New("invalid run status in scheduled task snapshot")
		}
	}
	return nil
}

func snapshotID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// ImportSnapshot restores records without arming schedules. Historical sends
// cannot be replayed against this instance, even after a task is re-enabled.
func ImportSnapshot(ctx context.Context, db *storage.DB, instanceID string, snapshot Snapshot) error {
	if err := snapshot.Validate(); err != nil {
		return err
	}
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range snapshot.Tasks {
		tools, err := json.Marshal(item.Tools)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO scheduled_tasks (instance_id, `+taskColumns+`, deleted_at)
			VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`), instanceID, item.ID, item.Revision,
			item.Name, item.Kind, item.Cron, writeInstant(item.RunAt), item.Timezone, item.Platform, item.AdapterID,
			item.MessageType, item.TargetID, item.Content, string(tools), writeInstant(item.CreatedAt), writeInstant(item.UpdatedAt), writeInstant(item.DeletedAt)); err != nil {
			return fmt.Errorf("restore scheduled task: %w", err)
		}
	}
	restored := instant(time.Now())
	for _, item := range snapshot.Runs {
		switch item.Status {
		case StatusRunning:
			item.Status, item.Error, item.FinishedAt = StatusCanceled, "generation interrupted in backup", &restored
		case StatusSending:
			item.Status, item.Error, item.FinishedAt = StatusUnknown, "delivery was in flight in backup", &restored
		}
		if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO scheduled_task_runs (instance_id, task_id, task_revision,
			platform, adapter_id, message_type, target_id, `+runColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			instanceID, item.TaskID, item.Revision, item.Platform, item.AdapterID, item.MessageType, item.TargetID, item.ID,
			item.ScheduledAt.UnixMicro(), writeInstant(item.StartedAt), writeInstant(item.FinishedAt), item.Status, item.Output,
			item.Error, item.Model, item.Usage); err != nil {
			return fmt.Errorf("restore scheduled task run: %w", err)
		}
	}
	return tx.Commit()
}
