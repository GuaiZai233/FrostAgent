package scheduledtasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	pollInterval     = time.Minute
	finishTimeout    = 5 * time.Second
	maxRecoveryBatch = 32
)

type claimedRun struct {
	task Task
	run  Run
}

// Run activates the worker. On cancellation it drains its last scheduled
// execution and any admitted resend before returning. The caller owns the
// instance lifetime and waits for this worker before replacing the service.
func (s *Service) Run(ctx context.Context) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}
	defer s.running.Store(false)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := s.recoverRuns(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.report(fmt.Errorf("recover scheduled runs: %w", err))
			timer := time.NewTimer(pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		break
	}
	// Activation starts after startup recovery. Later reconciliation leaves
	// this cutoff intact so reminders due during active service can still run.
	cutoff := instant(s.now())
	s.workerMu.Lock()
	s.workerCtx = ctx
	s.workerMu.Unlock()
	var jobDone <-chan struct{}
	defer func() {
		s.workerMu.Lock()
		s.workerCtx = nil
		s.workerMu.Unlock()
		if jobDone != nil {
			<-jobDone
		}
		s.resends.Wait()
	}()

	for ctx.Err() == nil {
		var job *claimedRun
		wait := pollInterval
		if jobDone == nil && s.reconcile.Load() && take(ctx, s.delivery, false) {
			// Neither a scheduled execution nor a manual resend can be active.
			// Classify stranded rows without invoking either external callback.
			s.reconcile.Store(false)
			err := s.recoverRuns(ctx)
			release(s.delivery)
			if err != nil {
				s.reconcile.Store(true)
				if ctx.Err() == nil {
					s.report(fmt.Errorf("reconcile scheduled runs: %w", err))
				}
			}
		}
		if jobDone != nil || !s.reconcile.Load() {
			var err error
			job, wait, err = s.dispatch(ctx, cutoff, jobDone == nil)
			if err != nil && ctx.Err() == nil {
				s.reconcile.Store(true)
				s.report(fmt.Errorf("poll scheduled tasks: %w", err))
			}
		}
		if job != nil {
			done := make(chan struct{})
			jobDone = done
			go func() {
				defer close(done)
				s.execute(ctx, *job)
			}()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-jobDone:
			jobDone = nil
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (s *Service) dispatch(ctx context.Context, cutoff time.Time, workerIdle bool) (*claimedRun, time.Duration, error) {
	for i := 0; i < maxRecoveryBatch; i++ {
		task, err := readTask(s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT `+taskColumns+` FROM scheduled_tasks
			WHERE instance_id = ? AND enabled = 1 AND deleted_at IS NULL AND next_run_at IS NOT NULL
			ORDER BY next_run_at, id LIMIT 1`), s.instanceID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, pollInterval, nil
		}
		if err != nil {
			return nil, pollInterval, err
		}
		if !workerIdle && !task.NextRunAt.Before(cutoff) {
			// Keep polling while an execution is in flight, but do not create
			// an unbounded queue or mark active occurrences as downtime misses.
			return nil, pollInterval, nil
		}
		now := instant(s.now())
		if wait := task.NextRunAt.Sub(now); wait > 0 {
			return nil, min(wait, pollInterval), nil
		}
		job, err := s.claim(ctx, task, now, cutoff)
		if err != nil || job != nil {
			return job, pollInterval, err
		}
	}
	// Yield between batches so a large number of skipped schedules does not
	// delay cancellation or monopolize the application's single DB connection.
	return nil, time.Millisecond, nil
}

func (s *Service) claim(ctx context.Context, task Task, now, cutoff time.Time) (*claimedRun, error) {
	sc, err := scheduleFor(task)
	if err != nil {
		return nil, err
	}
	scheduled := *task.NextRunAt
	var next *time.Time
	status := StatusRunning
	var started, finished *time.Time
	started = &now
	if scheduled.Before(cutoff) {
		if sc.onceAt != nil {
			status, started, finished = StatusMissed, nil, &now
		} else {
			// The occurrence exactly at activation belongs to the active worker.
			next = sc.next(cutoff.Add(-time.Nanosecond))
			status = ""
		}
	} else {
		// Run the selected occurrence even when polling is late, then skip
		// any further occurrences already due so other tasks can make progress.
		next = sc.next(now)
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	updated, err := affected(tx.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_tasks SET next_run_at = ?
		WHERE instance_id = ? AND id = ? AND revision = ? AND enabled = 1 AND deleted_at IS NULL AND next_run_at = ?`),
		writeInstant(next), s.instanceID, task.ID, task.Revision, scheduled.UnixMicro()))
	if err != nil || !updated {
		return nil, err
	}
	id := uuid.NewString()
	var inserted bool
	if status != "" {
		inserted, err = affected(tx.ExecContext(ctx, s.db.Bind(`INSERT INTO scheduled_task_runs
			(instance_id, task_id, id, task_revision, platform, adapter_id, message_type, target_id,
			 scheduled_at, started_at, finished_at, status, output, error, model, usage)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', 0)
			ON CONFLICT (instance_id, task_id, scheduled_at) DO NOTHING`), s.instanceID, task.ID, id, task.Revision,
			task.Platform, task.AdapterID, task.MessageType, task.TargetID, scheduled.UnixMicro(),
			writeInstant(started), writeInstant(finished), status))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if !inserted || status != StatusRunning {
		return nil, nil
	}
	return &claimedRun{task: task, run: Run{ID: id, ScheduledAt: scheduled, StartedAt: started, Status: status}}, nil
}

func (s *Service) recoverRuns(ctx context.Context) error {
	_, err := s.db.SQL.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_task_runs SET
		status = CASE WHEN status = 'sending' THEN 'unknown' ELSE 'canceled' END,
		error = CASE WHEN status = 'sending' THEN 'Delivery was interrupted after sending began.'
			ELSE 'Execution was interrupted before sending.' END,
		finished_at = ? WHERE instance_id = ? AND status IN ('running', 'sending')`), s.now().UnixMicro(), s.instanceID)
	return err
}

func (s *Service) requestReconcile() {
	s.reconcile.Store(true)
	s.notify()
}

func (s *Service) execute(ctx context.Context, job claimedRun) {
	taskID, runID := job.task.ID, job.run.ID
	result, err := s.generateResult(ctx, job.task, job.run.ScheduledAt, true)
	switch {
	case ctx.Err() != nil || errors.Is(err, ErrConflict):
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusCanceled, "Execution was canceled or the task changed before sending.", result))
		return
	case err != nil:
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusFailed, safeError(err), result))
		return
	case result.Silent:
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusSilent, "", result))
		return
	}
	// Store the generated text while still pre-send. A crash before the
	// sending transition cannot authorize delivery; recovery retains the text.
	if err := s.saveResult(ctx, taskID, runID, result); err != nil {
		if ctx.Err() != nil {
			s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusCanceled, "Execution was canceled before sending.", result))
		} else {
			s.requestReconcile()
			s.report(err)
		}
		return
	}
	if !take(ctx, s.delivery, true) {
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusCanceled, "Execution was canceled before sending.", result))
		return
	}
	defer release(s.delivery)
	if s.deliver == nil {
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusFailed, "Delivery is unavailable.", result))
		return
	}
	_, err = s.beginSending(ctx, job.task, runID, false)
	if errors.Is(err, ErrConflict) {
		s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusCanceled, "The task changed before sending.", result))
		return
	}
	if err != nil {
		s.requestReconcile()
		if ctx.Err() != nil {
			s.report(s.finish(ctx, taskID, runID, StatusRunning, StatusCanceled, "Execution was canceled before sending.", result))
		} else {
			s.report(err)
		}
		return
	}
	if ctx.Err() != nil {
		s.report(s.finish(ctx, taskID, runID, StatusSending, StatusCanceled, "Execution was canceled before sending.", result))
		return
	}
	s.report(s.deliverSaved(ctx, job.task, runID, result))
}

func take(ctx context.Context, slot chan struct{}, wait bool) bool {
	if ctx.Err() != nil {
		return false
	}
	if wait {
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			return false
		}
	} else {
		select {
		case slot <- struct{}{}:
		default:
			return false
		}
	}
	if ctx.Err() != nil {
		release(slot)
		return false
	}
	return true
}

func release(slot chan struct{}) { <-slot }

func (s *Service) generateResult(ctx context.Context, task Task, at time.Time, wait bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if task.Kind == KindMessage {
		return Result{Output: task.Content}, nil
	}
	if s.generate == nil {
		return Result{}, ErrUnavailable
	}
	if !take(ctx, s.generation, wait) {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		return Result{}, ErrBusy
	}
	defer release(s.generation)
	if err := s.CheckRevision(ctx, task); err != nil {
		return Result{}, err
	}
	result, err := s.generate(ctx, task, at)
	result.Model = boundedMetadata(result.Model)
	result.Usage = min(max(result.Usage, 0), 2_147_483_647)
	if err != nil {
		// Partial failed generation must never become eligible for resend.
		result.Output = ""
		return result, err
	}
	if result.Silent {
		result.Output = ""
	} else if !validText(result.Output, maxOutputBytes, true) || strings.TrimSpace(result.Output) == "" {
		result.Output = ""
		return result, errors.New("generation did not return valid text or an explicit silent result")
	}
	return result, nil
}

type previewKey struct{}

// IsPreview reports whether the generation callback is serving a preview.
func IsPreview(ctx context.Context) bool {
	preview, _ := ctx.Value(previewKey{}).(bool)
	return preview
}

func (s *Service) Preview(ctx context.Context, id string) (Result, error) {
	task, err := s.Get(ctx, id)
	if err != nil {
		return Result{}, err
	}
	return s.generateResult(context.WithValue(ctx, previewKey{}, true), task, instant(s.now()), false)
}

func (s *Service) saveResult(ctx context.Context, taskID, runID string, result Result) error {
	_, err := s.db.SQL.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_task_runs SET output = ?, model = ?, usage = ?
		WHERE instance_id = ? AND task_id = ? AND id = ? AND status = 'running'`),
		result.Output, result.Model, result.Usage, s.instanceID, taskID, runID)
	return err
}

func (s *Service) finish(ctx context.Context, taskID, runID, from, status, detail string, result Result) error {
	// A canceled job still needs a durable terminal state. If persistence
	// itself fails, the worker reconciles the last durable phase.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	_, err := s.db.SQL.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_task_runs SET
		status = ?, finished_at = ?, output = ?, error = ?, model = ?, usage = ?
		WHERE instance_id = ? AND task_id = ? AND id = ? AND status = ?`), status, s.now().UnixMicro(),
		result.Output, detail, result.Model, result.Usage, s.instanceID, taskID, runID, from)
	if err != nil {
		s.requestReconcile()
	}
	return err
}

func (s *Service) beginSending(ctx context.Context, task Task, runID string, resend bool) (Run, error) {
	from := `status = 'running'`
	if resend {
		from = `status IN ('failed', 'unknown')`
	}
	// Lock the task row before authorizing the send, so even with multiple
	// database connections the authorization and edits have an ordering.
	// The committed sending status comes before any external side effect.
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, err
	}
	defer tx.Rollback()
	conflict := fmt.Errorf("%w: the run is not sendable with this task revision and destination", ErrConflict)
	locked, err := affected(tx.ExecContext(ctx, s.db.Bind(`UPDATE scheduled_tasks SET revision = revision
		WHERE instance_id = ? AND id = ? AND revision = ? AND enabled = 1 AND deleted_at IS NULL`),
		s.instanceID, task.ID, task.Revision))
	if err != nil {
		return Run{}, err
	}
	if !locked {
		return Run{}, conflict
	}
	run, err := readRun(tx.QueryRowContext(ctx, s.db.Bind(`UPDATE scheduled_task_runs SET
		status = 'sending', finished_at = NULL, error = ''
		WHERE instance_id = ? AND task_id = ? AND id = ? AND task_revision = ? AND output <> '' AND `+from+`
		AND EXISTS (SELECT 1 FROM scheduled_tasks t WHERE t.instance_id = scheduled_task_runs.instance_id
			AND t.id = scheduled_task_runs.task_id AND t.revision = scheduled_task_runs.task_revision
			AND t.enabled = 1 AND t.deleted_at IS NULL AND t.platform = scheduled_task_runs.platform
			AND t.adapter_id = scheduled_task_runs.adapter_id AND t.message_type = scheduled_task_runs.message_type
			AND t.target_id = scheduled_task_runs.target_id) RETURNING `+runColumns),
		s.instanceID, task.ID, runID, task.Revision))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, conflict
	}
	if err != nil {
		return Run{}, err
	}
	if err := tx.Commit(); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Service) deliverSaved(ctx context.Context, task Task, runID string, result Result) error {
	status, detail := StatusDelivered, ""
	if err := s.deliver(ctx, task, result.Output); err != nil {
		status, detail = StatusFailed, safeError(err)
		if errors.Is(err, ErrDeliveryUnknown) {
			status = StatusUnknown
		}
	}
	return s.finish(ctx, task.ID, runID, StatusSending, status, detail, result)
}

func (s *Service) Resend(ctx context.Context, taskID, runID string) (Run, error) {
	s.workerMu.Lock()
	workerCtx := s.workerCtx
	if workerCtx == nil || workerCtx.Err() != nil || s.deliver == nil {
		s.workerMu.Unlock()
		return Run{}, ErrUnavailable
	}
	// Register under the same gate that shutdown closes before waiting. A
	// replacement runtime must not recover a run while its old resend is live.
	s.resends.Add(1)
	s.workerMu.Unlock()
	defer s.resends.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(workerCtx, cancel)
	defer stop()
	if !take(ctx, s.delivery, false) {
		if err := ctx.Err(); err != nil {
			return Run{}, err
		}
		return Run{}, ErrBusy
	}
	defer func() {
		release(s.delivery)
		if s.reconcile.Load() {
			s.notify()
		}
	}()
	task, err := s.Get(ctx, taskID)
	if err != nil {
		return Run{}, err
	}
	previous, err := s.getRun(ctx, taskID, runID)
	if err != nil {
		return Run{}, err
	}
	run, err := s.beginSending(ctx, task, runID, true)
	if err != nil {
		if !errors.Is(err, ErrConflict) {
			s.requestReconcile()
		}
		return Run{}, err
	}
	result := Result{Output: run.Output, Model: run.Model, Usage: run.Usage}
	if err := ctx.Err(); err != nil {
		// No adapter call occurred; retain the earlier delivery outcome.
		s.report(s.finish(ctx, taskID, runID, StatusSending, previous.Status, previous.Error, result))
		return Run{}, err
	}
	if err := s.deliverSaved(ctx, task, runID, result); err != nil {
		return Run{}, err
	}
	return s.getRun(ctx, taskID, runID)
}

func safeError(err error) string { return boundedMetadata(err.Error()) }

func boundedMetadata(value string) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsControl(r) {
			r = ' '
		}
		if b.Len()+len(string(r)) > maxMetadataBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
