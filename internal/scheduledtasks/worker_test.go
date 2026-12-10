package scheduledtasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/google/uuid"
)

const fixtureInstance = "fixture-scheduler"
const fixtureOther = "fixture-other"

var fixtureTime = time.Date(2026, 4, 5, 13, 45, 0, 0, time.UTC)

func testDB(t *testing.T, backend storage.Backend) (*storage.DB, string, storage.Config) {
	t.Helper()
	root, config := t.TempDir(), storage.Config{Backend: backend}
	if backend == storage.Postgres {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		parsed, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		schema := "fa_scheduled_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		admin, err := sql.Open("pgx", base)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
				t.Error(err)
			}
			admin.Close()
		})
		if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatal(err)
		}
		q := parsed.Query()
		q.Set("search_path", schema)
		parsed.RawQuery = q.Encode()
		config.DSN = parsed.String()
	}
	db, err := storage.OpenWithConfig(t.Context(), root, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, id := range []string{fixtureInstance, fixtureOther} {
		if err := db.CreateInstance(t.Context(), storage.InstanceRecord{ID: id, Name: id, CreatedAt: fixtureTime}, 3); err != nil {
			t.Fatal(err)
		}
	}
	return db, root, config
}

func createTask(t *testing.T, s *Service, task Task) Task {
	t.Helper()
	created, err := s.Create(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func taskFixture() Task {
	return Task{Name: "Synthetic reminder", Enabled: true, Kind: KindMessage, Cron: "* * * * *",
		Timezone: "UTC", Platform: "qq", MessageType: "group", TargetID: "42", Content: "hello\nworld"}
}

func claimTask(t *testing.T, s *Service, id string) *claimedRun {
	t.Helper()
	task, err := s.Get(t.Context(), id)
	if err != nil || task.NextRunAt == nil {
		t.Fatalf("load task: %+v, %v", task, err)
	}
	job, err := s.claim(t.Context(), task, *task.NextRunAt, *task.NextRunAt)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v, %v", job, err)
	}
	return job
}

func onlyRun(t *testing.T, s *Service, taskID, status string) Run {
	t.Helper()
	runs, err := s.Runs(t.Context(), taskID)
	if err != nil || len(runs) != 1 || runs[0].Status != status {
		t.Fatalf("runs = %+v, %v; want one %s", runs, err, status)
	}
	return runs[0]
}

func TestAtomicClaimAndExplicitResend(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			db, _, _ := testDB(t, backend)
			ctx := t.Context()
			var generated, delivered int
			s := New(db, fixtureInstance, func(_ context.Context, _ Task, at time.Time) (Result, error) {
				generated++
				if !at.Equal(fixtureTime.Add(time.Minute)) {
					t.Errorf("generation at %s", at)
				}
				return Result{Output: "saved text", Model: "fixture model", Usage: 17}, nil
			}, func(_ context.Context, task Task, output string) error {
				delivered++
				if task.TargetID != "42" || output != "saved text" {
					t.Errorf("delivered %q to %q", output, task.TargetID)
				}
				switch delivered {
				case 1:
					return errors.New("adapter rejected message")
				case 2:
					return fmt.Errorf("adapter disconnected: %w", ErrDeliveryUnknown)
				default:
					return nil
				}
			}, nil, func(err error) { t.Error(err) })
			s.now = func() time.Time { return fixtureTime }
			draft := taskFixture()
			draft.Kind = KindAgent
			task := createTask(t, s, draft)
			other := New(db, fixtureOther, nil, nil, nil, nil)
			if _, err := other.Get(ctx, task.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("cross-instance Get: %v", err)
			}
			if err := other.Delete(ctx, task.ID, task.Revision); !errors.Is(err, ErrNotFound) {
				t.Fatalf("cross-instance Delete: %v", err)
			}

			stored, err := s.Get(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			type outcome struct {
				job *claimedRun
				err error
			}
			claims := make(chan outcome, 2)
			for range 2 {
				go func() {
					job, err := s.claim(ctx, stored, *task.NextRunAt, *task.NextRunAt)
					claims <- outcome{job, err}
				}()
			}
			var job *claimedRun
			for range 2 {
				result := <-claims
				if result.err != nil || (job != nil && result.job != nil) {
					t.Fatalf("unexpected duplicate or failed claim: %+v", result)
				}
				if result.job != nil {
					job = result.job
				}
			}
			if job == nil {
				t.Fatal("no claim advanced the schedule")
			}
			fresh, err := s.Get(ctx, task.ID)
			if err != nil || fresh.NextRunAt == nil || !fresh.NextRunAt.Equal(task.NextRunAt.Add(time.Minute)) {
				t.Fatalf("next time after claim: %+v, %v", fresh, err)
			}
			onlyRun(t, s, task.ID, StatusRunning)
			s.execute(ctx, *job)
			run := onlyRun(t, s, task.ID, StatusFailed)
			tasks, err := s.List(ctx)
			if err != nil || len(tasks) != 1 || tasks[0].LastRunStatus != StatusFailed || tasks[0].LastScheduledAt == nil ||
				!tasks[0].LastScheduledAt.Equal(run.ScheduledAt) || tasks[0].ConsecutiveFailures != 1 {
				t.Fatalf("task summaries: %+v, %v", tasks, err)
			}
			if run.Output != "saved text" || run.Model != "fixture model" || run.Usage != 17 || run.Error != "adapter rejected message" {
				t.Fatalf("terminal fields not persisted: %+v", run)
			}
			// Enable the explicit action without running the scheduler clock.
			s.workerCtx = ctx
			run, err = s.Resend(ctx, task.ID, run.ID)
			if err != nil || run.Status != StatusUnknown || run.Error == "" {
				t.Fatalf("unknown resend: %+v, %v", run, err)
			}
			run, err = s.Resend(ctx, task.ID, run.ID)
			if err != nil || run.Status != StatusDelivered || run.Error != "" || generated != 1 || delivered != 3 {
				t.Fatalf("final resend: %+v, %v (generated=%d, sent=%d)", run, err, generated, delivered)
			}
			if _, err := s.Resend(ctx, task.ID, run.ID); !errors.Is(err, ErrConflict) {
				t.Fatalf("allowed resend of delivered run: %v", err)
			}
			onlyRun(t, s, task.ID, StatusDelivered)
		})
	}
}

func TestRevisionAndDestinationPreventSend(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	ctx := t.Context()
	var sent int
	var s *Service
	s = New(db, fixtureInstance, func(ctx context.Context, task Task, _ time.Time) (Result, error) {
		task.TargetID = "43"
		if _, err := s.Update(ctx, task.ID, task); err != nil {
			return Result{}, err
		}
		return Result{Output: "no longer authorized"}, nil
	}, func(context.Context, Task, string) error {
		sent++
		return nil
	}, nil, func(err error) { t.Error(err) })
	s.now = func() time.Time { return fixtureTime }
	draft := taskFixture()
	draft.Kind = KindAgent
	task := createTask(t, s, draft)
	job := claimTask(t, s, task.ID)
	s.execute(ctx, *job)
	if run := onlyRun(t, s, task.ID, StatusCanceled); run.Output != "no longer authorized" || sent != 0 {
		t.Fatalf("stale generation: %+v (sent=%d)", run, sent)
	}

	// Even a destination mismatch that somehow leaves the version intact
	// cannot authorize manual resend of the original output.
	task = createTask(t, s, taskFixture())
	job = claimTask(t, s, task.ID)
	if err := s.finish(ctx, task.ID, job.run.ID, StatusRunning, StatusFailed, "fixture", Result{Output: "saved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.ExecContext(ctx, `UPDATE scheduled_tasks SET target_id='99' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	s.workerCtx = ctx
	if _, err := s.Resend(ctx, task.ID, job.run.ID); !errors.Is(err, ErrConflict) || sent != 0 {
		t.Fatalf("allowed resend to a changed destination: %v (sent=%d)", err, sent)
	}
	if err := s.Delete(ctx, task.ID, task.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted task still in public view: %v", err)
	}
	if _, err := s.getRun(ctx, task.ID, job.run.ID); err != nil {
		t.Fatalf("lost deleted task's run: %v", err)
	}
}

func TestRecoverInterruptedRunsAndSkipDowntime(t *testing.T) {
	db, root, config := testDB(t, storage.SQLite)
	ctx := t.Context()
	s := New(db, fixtureInstance, nil, nil, nil, nil)
	s.now = func() time.Time { return fixtureTime }
	draft := taskFixture()
	draft.Cron, draft.RunAt = "", instantPtr(fixtureTime.Add(time.Minute))
	preSend := createTask(t, s, draft)
	inSend := createTask(t, s, draft)
	draft.RunAt = instantPtr(fixtureTime.Add(2 * time.Minute))
	missed := createTask(t, s, draft)
	recurring := createTask(t, s, taskFixture())
	preSendJob := claimTask(t, s, preSend.ID)
	if err := s.saveResult(ctx, preSend.ID, preSendJob.run.ID, Result{Output: "prepared"}); err != nil {
		t.Fatal(err)
	}
	job := claimTask(t, s, inSend.ID)
	if err := s.saveResult(ctx, inSend.ID, job.run.ID, Result{Output: "stored before send"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.beginSending(ctx, job.task, job.run.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenWithConfig(ctx, root, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cutoff := fixtureTime.Add(2*time.Hour + 16*time.Second)
	var now atomic.Int64
	now.Store(cutoff.UnixMicro())
	delivered := make(chan string, 4)
	s = New(db, fixtureInstance, nil, func(_ context.Context, task Task, _ string) error {
		delivered <- task.ID
		return nil
	}, nil, func(err error) { t.Error(err) })
	var firstClockRead atomic.Bool
	s.now = func() time.Time {
		// Simulate time passing between the start and end of recovery.
		if firstClockRead.CompareAndSwap(false, true) {
			return fixtureTime.Add(time.Minute + time.Second)
		}
		return time.UnixMicro(now.Load()).UTC()
	}
	workerCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.Run(workerCtx) }()
	defer func() { cancel(); <-stopped }()
	wantNext := cutoff.Truncate(time.Minute).Add(time.Minute)
	waitFor(t, func() bool {
		task, err := s.Get(ctx, recurring.ID)
		return err == nil && task.NextRunAt != nil && task.NextRunAt.Equal(wantNext)
	})
	if run := onlyRun(t, s, preSend.ID, StatusCanceled); run.Output != "prepared" {
		t.Fatalf("recovery lost pre-send output: %+v", run)
	}
	if run := onlyRun(t, s, inSend.ID, StatusUnknown); run.Output != "stored before send" {
		t.Fatalf("recovery lost sending output: %+v", run)
	}
	if run := onlyRun(t, s, missed.ID, StatusMissed); run.StartedAt != nil || !run.ScheduledAt.Equal(*draft.RunAt) {
		t.Fatalf("missed one-shot: %+v", run)
	}
	if runs, err := s.Runs(ctx, recurring.ID); err != nil || len(runs) != 0 {
		t.Fatalf("replayed recurring downtime: %+v, %v", runs, err)
	}
	select {
	case id := <-delivered:
		t.Fatalf("automatically sent during recovery: %s", id)
	default:
	}

	// The next occurrence belongs to the active worker, even if polling is
	// late. It must not be treated as downtime by subsequent iterations.
	now.Store(wantNext.Add(15 * time.Second).UnixMicro())
	s.notify()
	select {
	case id := <-delivered:
		if id != recurring.ID {
			t.Fatalf("unexpected active delivery from %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not deliver active occurrence")
	}
	waitFor(t, func() bool {
		runs, err := s.Runs(ctx, recurring.ID)
		return err == nil && len(runs) == 1 && runs[0].Status == StatusDelivered
	})
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("condition was not satisfied")
		}
	}
}

func TestPreviewSharesAgentCapacityAndNeverSends(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	started := make(chan struct{})
	var sent atomic.Int32
	s := New(db, fixtureInstance, func(ctx context.Context, _ Task, _ time.Time) (Result, error) {
		close(started)
		<-ctx.Done()
		return Result{}, ctx.Err()
	}, func(context.Context, Task, string) error {
		sent.Add(1)
		return nil
	}, func() []ToolOption { return []ToolOption{{ID: "fixture/tool", Label: "Tool"}} }, func(err error) { t.Error(err) })
	s.now = func() time.Time { return fixtureTime }
	draft := taskFixture()
	draft.Kind, draft.Tools = KindAgent, []string{"fixture/tool"}
	task := createTask(t, s, draft)
	job := claimTask(t, s, task.ID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	go func() { defer close(finished); s.execute(ctx, *job) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached generator")
	}
	if _, err := s.Preview(t.Context(), task.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("preview exceeded shared generator capacity: %v", err)
	}
	cancel()
	<-finished
	onlyRun(t, s, task.ID, StatusCanceled)
	message := createTask(t, s, taskFixture())
	preview, err := s.Preview(t.Context(), message.ID)
	if err != nil || preview.Output != message.Content || sent.Load() != 0 {
		t.Fatalf("message preview: %+v, %v, sent=%d", preview, err, sent.Load())
	}
	if runs, err := s.Runs(t.Context(), message.ID); err != nil || len(runs) != 0 {
		t.Fatalf("preview created a run: %+v, %v", runs, err)
	}
}

func TestWorkerCancelsAndDrainsResend(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	ctx := t.Context()
	entered, canceled := make(chan struct{}), make(chan struct{})
	releaseSender := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseSender) }) }
	s := New(db, fixtureInstance, nil, func(ctx context.Context, _ Task, _ string) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-releaseSender
		return ErrDeliveryUnknown
	}, nil, func(err error) { t.Error(err) })
	s.now = func() time.Time { return fixtureTime }
	task := createTask(t, s, taskFixture())
	job := claimTask(t, s, task.ID)
	if err := s.finish(ctx, task.ID, job.run.ID, StatusRunning, StatusFailed, "fixture", Result{Output: "saved"}); err != nil {
		t.Fatal(err)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.Run(workerCtx) }()
	defer func() { cancel(); unblock(); <-stopped }()
	waitFor(t, func() bool {
		s.workerMu.Lock()
		defer s.workerMu.Unlock()
		return s.workerCtx != nil
	})
	resent := make(chan error, 1)
	go func() {
		_, err := s.Resend(ctx, task.ID, job.run.ID)
		resent <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("resend never reached the adapter")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("resend context was not canceled")
	}
	select {
	case <-stopped:
		t.Fatal("worker returned while an admitted resend was still in flight")
	default:
	}
	unblock()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not drain")
	}
	if err := <-resent; !errors.Is(err, context.Canceled) {
		t.Fatalf("resend return: %v", err)
	}
	onlyRun(t, s, task.ID, StatusUnknown)
}

func TestPausedPreviewCanCheckRevisionButEditedTaskCannot(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	var s *Service
	s = New(db, fixtureInstance, func(ctx context.Context, task Task, _ time.Time) (Result, error) {
		if !IsPreview(ctx) {
			t.Error("expected preview context")
		}
		if err := s.CheckRevision(ctx, task); err != nil {
			return Result{}, err
		}
		edit := task
		edit.Name = "changed during preview"
		if _, err := s.Update(ctx, task.ID, edit); err != nil {
			t.Error(err)
			return Result{}, err
		}
		return Result{}, s.CheckRevision(ctx, task)
	}, nil, nil, nil)
	s.now = func() time.Time { return fixtureTime }
	draft := taskFixture()
	draft.Kind, draft.Enabled = KindAgent, false
	task := createTask(t, s, draft)
	if err := s.CheckRevision(t.Context(), task); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted paused scheduled task: %v", err)
	}
	if _, err := s.Preview(t.Context(), task.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted an edited preview: %v", err)
	}
}

func TestActiveWorkerReconcilesFailedTerminalWrite(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	ctx := t.Context()
	var now atomic.Int64
	now.Store(fixtureTime.UnixMicro())
	var sent atomic.Int32
	logged := make(chan error, 4)
	reminderAt := fixtureTime.Add(time.Minute + time.Second)
	s := New(db, fixtureInstance, nil, func(context.Context, Task, string) error {
		sent.Add(1)
		// The reminder comes due while the first delivery is in flight.
		now.Store(reminderAt.Add(time.Second).UnixMicro())
		return nil
	}, nil, func(err error) { logged <- err })
	s.now = func() time.Time { return time.UnixMicro(now.Load()).UTC() }
	task := createTask(t, s, taskFixture())
	draft := taskFixture()
	draft.Cron, draft.RunAt, draft.Content = "", &reminderAt, "fixed reminder"
	reminder := createTask(t, s, draft)
	if _, err := db.SQL.ExecContext(ctx, `CREATE TRIGGER fixture_fail_terminal BEFORE UPDATE OF status ON scheduled_task_runs
	  WHEN NEW.status = 'delivered' AND NEW.output <> 'fixed reminder'
	  BEGIN SELECT RAISE(FAIL, 'fixture terminal write failure'); END`); err != nil {
		t.Fatal(err)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() { defer close(finished); s.Run(workerCtx) }()
	defer func() { cancel(); <-finished }()
	waitFor(t, func() bool {
		s.workerMu.Lock()
		defer s.workerMu.Unlock()
		return s.workerCtx != nil
	})
	now.Store(task.NextRunAt.UnixMicro())
	s.notify()
	waitFor(t, func() bool {
		runs, err := s.Runs(ctx, reminder.ID)
		return err == nil && len(runs) == 1 && runs[0].Status == StatusDelivered
	})
	if run := onlyRun(t, s, task.ID, StatusUnknown); run.Output != task.Content || sent.Load() != 2 {
		t.Fatalf("reconciled run = %+v, delivery calls = %d", run, sent.Load())
	}
	select {
	case err := <-logged:
		if !strings.Contains(err.Error(), "fixture terminal write failure") {
			t.Fatal(err)
		}
	default:
		t.Fatal("failed SQL did not surface to the error logger")
	}
}

func TestListFailureStreakIgnoresInFlightRuns(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	s := New(db, fixtureInstance, nil, nil, nil, nil)
	s.now = func() time.Time { return fixtureTime }
	task := createTask(t, s, taskFixture())
	for _, status := range []string{StatusFailed, StatusSilent, StatusFailed, StatusUnknown, StatusRunning} {
		job := claimTask(t, s, task.ID)
		if status != StatusRunning {
			if err := s.finish(t.Context(), task.ID, job.run.ID, StatusRunning, status, "", Result{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	listed, err := s.List(t.Context())
	if err != nil || len(listed) != 1 || listed[0].LastRunStatus != StatusRunning || listed[0].ConsecutiveFailures != 2 ||
		listed[0].LastScheduledAt == nil || !listed[0].LastScheduledAt.Equal(fixtureTime.Add(5*time.Minute)) {
		t.Fatalf("task history summary = %+v, %v", listed, err)
	}
}

func TestSlowRecurringAgentDoesNotDrainBacklogBeforeFixedReminder(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	ctx := t.Context()
	now := fixtureTime
	s := New(db, fixtureInstance, func(context.Context, Task, time.Time) (Result, error) {
		now = now.Add(90 * time.Second)
		return Result{Silent: true}, nil
	}, func(context.Context, Task, string) error {
		return nil
	}, nil, func(err error) { t.Error(err) })
	s.now = func() time.Time { return now }
	draft := taskFixture()
	draft.Kind = KindAgent
	agent := createTask(t, s, draft)
	draft.Kind, draft.Cron = KindMessage, ""
	draft.RunAt = instantPtr(fixtureTime.Add(4*time.Minute + 10*time.Second))
	reminder := createTask(t, s, draft)

	// Start with ordinary polling jitter, then let each Agent execution
	// advance the clock by more than one Cron period.
	now = agent.NextRunAt.Add(15 * time.Second)
	for minute := 1; minute <= 3; minute++ {
		wantAt := fixtureTime.Add(time.Duration(minute) * time.Minute)
		job, _, err := s.dispatch(ctx, fixtureTime, true)
		if err != nil || job == nil || job.task.ID != agent.ID || !job.run.ScheduledAt.Equal(wantAt) {
			t.Fatalf("dispatch Agent scheduled for %s: %+v, %v", wantAt, job, err)
		}
		s.execute(ctx, *job)
	}

	// The minute-four occurrence was already due when minute three was
	// claimed. The reminder gets its turn before the next Agent execution.
	job, _, err := s.dispatch(ctx, fixtureTime, true)
	if err != nil || job == nil || job.task.ID != reminder.ID || !job.run.ScheduledAt.Equal(*reminder.RunAt) {
		t.Fatalf("dispatch fixed reminder: %+v, %v", job, err)
	}
	s.execute(ctx, *job)
	onlyRun(t, s, reminder.ID, StatusDelivered)
}

func TestSlowAgentTimeoutDoesNotBlockNextFixedReminder(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	var now atomic.Int64
	now.Store(fixtureTime.UnixMicro())
	agentStarted := make(chan struct{})
	delivered := make(chan string, 2)
	s := New(db, fixtureInstance, func(ctx context.Context, _ Task, _ time.Time) (Result, error) {
		// Mirror the injected runtime callback deadline without a 90s wait.
		ctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		close(agentStarted)
		<-ctx.Done()
		return Result{Output: "incomplete output", Model: "fixture model", Usage: 5}, ctx.Err()
	}, func(_ context.Context, task Task, _ string) error {
		delivered <- task.ID
		return nil
	}, nil, func(err error) { t.Error(err) })
	s.now = func() time.Time { return time.UnixMicro(now.Load()).UTC() }
	draft := taskFixture()
	draft.Kind, draft.Cron, draft.RunAt = KindAgent, "", instantPtr(fixtureTime.Add(time.Minute))
	agent := createTask(t, s, draft)
	draft.Kind, draft.RunAt = KindMessage, instantPtr(fixtureTime.Add(time.Minute+time.Second))
	reminder := createTask(t, s, draft)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.Run(ctx) }()
	defer func() { cancel(); <-stopped }()
	waitFor(t, func() bool {
		s.workerMu.Lock()
		defer s.workerMu.Unlock()
		return s.workerCtx != nil
	})
	now.Store(reminder.NextRunAt.UnixMicro())
	s.notify()
	select {
	case <-agentStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("agent never started")
	}
	select {
	case got := <-delivered:
		if got != reminder.ID {
			t.Fatalf("unexpected delivery from %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fixed reminder remained blocked after agent timeout")
	}
	failed := onlyRun(t, s, agent.ID, StatusFailed)
	if failed.Output != "" || failed.Usage != 5 || failed.Model != "fixture model" {
		t.Fatalf("failed generation lost metadata or saved partial output: %+v", failed)
	}
	waitFor(t, func() bool {
		runs, err := s.Runs(t.Context(), reminder.ID)
		return err == nil && len(runs) == 1 && runs[0].Status == StatusDelivered
	})
}
