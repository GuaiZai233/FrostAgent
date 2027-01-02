package scheduledtasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

const taskColumns = `id, revision, name, enabled, kind, cron, run_at, timezone, platform,
	adapter_id, message_type, target_id, content, tools_json, next_run_at, created_at, updated_at`
const runColumns = `id, scheduled_at, started_at, finished_at, status, output, error, model, usage`
const maxRunsPerPage = 100

type scanner interface{ Scan(...any) error }

func readTask(row scanner) (Task, error) {
	var task Task
	var enabled int
	var runAt, next, created, updated sql.NullInt64
	var tools string
	if err := row.Scan(&task.ID, &task.Revision, &task.Name, &enabled, &task.Kind, &task.Cron, &runAt,
		&task.Timezone, &task.Platform, &task.AdapterID, &task.MessageType, &task.TargetID,
		&task.Content, &tools, &next, &created, &updated); err != nil {
		return Task{}, err
	}
	if err := json.Unmarshal([]byte(tools), &task.Tools); err != nil {
		return Task{}, fmt.Errorf("decode scheduled task tool selections: %w", err)
	}
	task.Enabled = enabled == 1
	task.RunAt, task.NextRunAt = readInstant(runAt), readInstant(next)
	task.CreatedAt, task.UpdatedAt = readInstant(created), readInstant(updated)
	return task, nil
}

func readRun(row scanner) (Run, error) {
	var run Run
	var scheduled int64
	var started, finished sql.NullInt64
	err := row.Scan(&run.ID, &scheduled, &started, &finished, &run.Status, &run.Output, &run.Error, &run.Model, &run.Usage)
	run.ScheduledAt = time.UnixMicro(scheduled).UTC()
	run.StartedAt, run.FinishedAt = readInstant(started), readInstant(finished)
	return run, err
}

func readInstant(raw sql.NullInt64) *time.Time {
	if !raw.Valid {
		return nil
	}
	return instantPtr(time.UnixMicro(raw.Int64))
}

func writeInstant(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMicro()
}

func bit(value bool) int {
	if value {
		return 1
	}
	return 0
}

func affected(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

func (s *Service) Create(ctx context.Context, task Task) (Task, error) {
	now := instant(s.now())
	sc, err := s.validate(&task, now)
	if err != nil {
		return Task{}, err
	}
	next := sc.next(now)
	if task.RunAt != nil && next == nil {
		return Task{}, invalid("run_at must be in the future")
	}
	if !task.Enabled {
		next = nil
	}
	tools, err := json.Marshal(task.Tools)
	if err != nil {
		return Task{}, err
	}
	id := uuid.NewString()
	stored, err := readTask(s.db.SQL.QueryRowContext(ctx, s.db.Bind(`INSERT INTO scheduled_tasks (instance_id, `+taskColumns+`)
		VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING `+taskColumns),
		s.instanceID, id, task.Name, bit(task.Enabled), task.Kind, task.Cron, writeInstant(task.RunAt), task.Timezone,
		task.Platform, task.AdapterID, task.MessageType, task.TargetID, task.Content, string(tools), writeInstant(next),
		now.UnixMicro(), now.UnixMicro()))
	if err != nil {
		return Task{}, fmt.Errorf("create scheduled task: %w", err)
	}
	s.notify()
	return stored, nil
}

func (s *Service) Get(ctx context.Context, id string) (Task, error) {
	task, err := readTask(s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT `+taskColumns+`
		FROM scheduled_tasks WHERE instance_id = ? AND id = ? AND deleted_at IS NULL`), s.instanceID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	return task, err
}

// CheckRevision rejects a task snapshot if the current editable task has a
// different revision or was deleted. Scheduled callbacks also require the task
// to remain enabled; a preview may explicitly inspect a paused task.
func (s *Service) CheckRevision(ctx context.Context, task Task) error {
	return s.RevisionCheck(ctx, task)(ctx)
}

// RevisionCheck captures the scheduler's preview mode before crossing a service
// boundary. Every lookup still uses the live query's deadline and cancellation.
func (s *Service) RevisionCheck(ctx context.Context, task Task) func(context.Context) error {
	id, revision, preview := task.ID, task.Revision, bit(IsPreview(ctx))
	return func(call context.Context) error {
		var marker int
		err := s.db.SQL.QueryRowContext(call, s.db.Bind(`SELECT 1 FROM scheduled_tasks
			WHERE instance_id = ? AND id = ? AND revision = ? AND deleted_at IS NULL
			AND (enabled = 1 OR ? = 1)`), s.instanceID, id, revision, preview).Scan(&marker)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: the task changed before execution", ErrConflict)
		}
		return err
	}
}

func (s *Service) List(ctx context.Context) ([]Task, error) {
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`SELECT `+taskColumns+`
		FROM scheduled_tasks WHERE instance_id = ? AND deleted_at IS NULL ORDER BY created_at, id`), s.instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []Task{}
	for rows.Next() {
		task, err := readTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(tasks) > 0 {
		if err := s.addRunSummaries(ctx, tasks); err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

func (s *Service) addRunSummaries(ctx context.Context, tasks []Task) error {
	// The unique instance/task/time index supports the newest occurrence and
	// streak-boundary scans. Read only fixed-size metadata for each task.
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`WITH summary AS (
		SELECT t.instance_id, t.id,
			(SELECT r.scheduled_at FROM scheduled_task_runs r WHERE r.instance_id = t.instance_id
				AND r.task_id = t.id ORDER BY r.scheduled_at DESC LIMIT 1) AS latest,
			(SELECT r.scheduled_at FROM scheduled_task_runs r WHERE r.instance_id = t.instance_id
				AND r.task_id = t.id AND r.status NOT IN ('running', 'sending', 'failed', 'unknown')
				ORDER BY r.scheduled_at DESC LIMIT 1) AS last_nonfailure
		FROM scheduled_tasks t WHERE t.instance_id = ? AND t.deleted_at IS NULL
	)
	SELECT s.id, newest.scheduled_at, newest.status,
		(SELECT COUNT(*) FROM scheduled_task_runs r WHERE r.instance_id = s.instance_id AND r.task_id = s.id
			AND r.status IN ('failed', 'unknown') AND r.scheduled_at > COALESCE(s.last_nonfailure, -9223372036854775807))
	FROM summary s JOIN scheduled_task_runs newest ON newest.instance_id = s.instance_id
		AND newest.task_id = s.id AND newest.scheduled_at = s.latest`), s.instanceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[string]*Task, len(tasks))
	for i := range tasks {
		byID[tasks[i].ID] = &tasks[i]
	}
	for rows.Next() {
		var id, status string
		var at int64
		var failures int64
		if err := rows.Scan(&id, &at, &status, &failures); err != nil {
			return err
		}
		if task := byID[id]; task != nil {
			task.LastRunStatus = status
			task.LastScheduledAt = instantPtr(time.UnixMicro(at))
			task.ConsecutiveFailures = failures
		}
	}
	return rows.Err()
}

func (s *Service) Update(ctx context.Context, id string, task Task) (Task, error) {
	old, err := s.Get(ctx, id)
	if err != nil {
		return Task{}, err
	}
	if task.Revision <= 0 {
		return Task{}, invalid("revision is required")
	}
	if task.Revision != old.Revision {
		return Task{}, fmt.Errorf("%w: the task changed; reload before editing", ErrConflict)
	}
	if task.ID != "" && task.ID != id {
		return Task{}, invalid("task ID does not match the request path")
	}
	now := instant(s.now())
	// A revoked tool must not make an existing task impossible to pause.
	preserveUnavailableTools := !task.Enabled && slices.Equal(task.Tools, old.Tools)
	sc, err := s.validateTask(&task, now, preserveUnavailableTools)
	if err != nil {
		return Task{}, err
	}
	sameOnce := old.RunAt != nil && task.RunAt != nil && old.RunAt.Equal(*task.RunAt)
	sameSchedule := sameOnce || (task.Cron != "" && old.Cron == task.Cron && old.Timezone == task.Timezone)
	preserveNext := sameSchedule && old.Enabled && task.Enabled
	next := sc.next(now)
	if task.RunAt != nil && next == nil && (!sameOnce || (task.Enabled && !old.Enabled)) {
		return Task{}, invalid("run_at must be in the future")
	}
	if !task.Enabled {
		next = nil
	}
	tools, err := json.Marshal(task.Tools)
	if err != nil {
		return Task{}, err
	}
	// Preserve the live DB value, not the loaded snapshot: a worker may have
	// advanced the schedule between reading it and applying this edit.
	stored, err := readTask(s.db.SQL.QueryRowContext(ctx, s.db.Bind(`UPDATE scheduled_tasks SET
		revision = revision + 1, name = ?, enabled = ?, kind = ?, cron = ?, run_at = ?, timezone = ?,
		platform = ?, adapter_id = ?, message_type = ?, target_id = ?, content = ?, tools_json = ?,
		next_run_at = CASE WHEN ? = 1 THEN next_run_at ELSE ? END, updated_at = ?
		WHERE instance_id = ? AND id = ? AND revision = ? AND deleted_at IS NULL RETURNING `+taskColumns),
		task.Name, bit(task.Enabled), task.Kind, task.Cron, writeInstant(task.RunAt), task.Timezone,
		task.Platform, task.AdapterID, task.MessageType, task.TargetID, task.Content, string(tools), bit(preserveNext),
		writeInstant(next), now.UnixMicro(), s.instanceID, id, old.Revision))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, fmt.Errorf("%w: the task changed; reload before editing", ErrConflict)
	}
	if err != nil {
		return Task{}, fmt.Errorf("update scheduled task: %w", err)
	}
	s.notify()
	return stored, nil
}

func (s *Service) Delete(ctx context.Context, id string, revision int64) error {
	if revision <= 0 {
		return invalid("revision is required")
	}
	now := s.now().UnixMicro()
	// Keep history durable until the parent instance is deleted. A tombstone
	// also makes every prepared send from the deleted revision ineligible.
	ok, err := affected(s.db.SQL.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_tasks SET
		deleted_at = ?, enabled = 0, next_run_at = NULL, revision = revision + 1, updated_at = ?
		WHERE instance_id = ? AND id = ? AND revision = ? AND deleted_at IS NULL`), now, now, s.instanceID, id, revision))
	if err != nil {
		return err
	}
	if !ok {
		if _, err := s.Get(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: the task changed; reload before deleting", ErrConflict)
	}
	s.notify()
	return nil
}

func (s *Service) Runs(ctx context.Context, id string) ([]Run, error) {
	return s.listRuns(ctx, id, nil)
}

func (s *Service) listRuns(ctx context.Context, id string, before *time.Time) ([]Run, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	query := `SELECT ` + runColumns + ` FROM scheduled_task_runs WHERE instance_id = ? AND task_id = ?`
	args := []any{s.instanceID, id}
	if before != nil {
		query += ` AND scheduled_at < ?`
		args = append(args, before.UnixMicro())
	}
	query += ` ORDER BY scheduled_at DESC LIMIT ?`
	args = append(args, maxRunsPerPage)
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := []Run{}
	for rows.Next() {
		run, err := readRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func (s *Service) getRun(ctx context.Context, taskID, runID string) (Run, error) {
	run, err := readRun(s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT `+runColumns+` FROM scheduled_task_runs
		WHERE instance_id = ? AND task_id = ? AND id = ?`), s.instanceID, taskID, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return run, err
}
