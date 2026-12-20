package pluginlife

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeferredWorkerAdmissionRegression(t *testing.T) {
	m := NewDeferred(t.Context(), nil)
	defer m.Close()
	started := make(chan struct{}, 4)
	changes := make(chan Key, 2)
	base := Key{"base", "value"}
	observer := fixture("observer", export)
	observer.Optional = []Key{base}
	observer.Changed = func(_ *Run, key Key, _ Service) { changes <- key }
	register(t, m, observer)
	register(t, m, fixture("base", func(ctx context.Context, r *Run) error {
		if err := export(ctx, r); err != nil {
			return err
		}
		return r.Go(func(ctx context.Context) error {
			started <- struct{}{}
			<-ctx.Done()
			return nil
		})
	}))
	m.mu.Lock()
	workersStarted := m.slots["base"].live.workersStarted
	m.mu.Unlock()
	if workersStarted {
		t.Fatal("worker admitted before Start")
	}
	select {
	case <-started:
		t.Fatal("worker ran before Start")
	case <-changes:
		t.Fatal("optional observer ran before Start")
	default:
	}
	m.Start()
	receive(t, started)
	if key := receive(t, changes); key != base {
		t.Fatalf("optional change %v", key)
	}
	m.Start()
	m.mu.Lock()
	admitted := m.slots["base"].live.workersStarted
	m.mu.Unlock()
	if !admitted {
		t.Fatal("Start did not admit published generation")
	}
}

func TestProviderWaitsForPreparingConsumerRollbackRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	providerCleanup := make(chan struct{})
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(providerCleanup); return nil })
		return export(ctx, r)
	}))
	key := Key{"provider", "value"}
	activation, cleanupStarted := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	consumerDone := make(chan error, 1)
	go func() {
		consumerDone <- m.Register(t.Context(), fixture("consumer", func(ctx context.Context, r *Run) error {
			close(activation)
			r.Own(func() error {
				close(cleanupStarted)
				<-release
				return nil
			})
			<-ctx.Done()
			return ctx.Err()
		}, key), true)
	}()
	receive(t, activation)
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("provider") }()
	receive(t, cleanupStarted)
	select {
	case <-providerCleanup:
		t.Fatal("provider disposed before active consumer rollback")
	default:
	}
	select {
	case err := <-disableDone:
		t.Fatalf("disable returned before consumer rollback: %v", err)
	default:
	}
	if status, ok := m.Status("consumer"); !ok || status.State != Waiting {
		t.Fatalf("graph queries blocked or wrong: %+v %t", status, ok)
	}
	close(release)
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, consumerDone); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	receive(t, providerCleanup)
}

func TestProviderWaitsForDrainingConsumerRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	providerCleanup := make(chan struct{})
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(providerCleanup); return nil })
		return export(ctx, r)
	}))
	key := Key{"provider", "value"}
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	var consumer *Run
	register(t, m, fixture("consumer", func(ctx context.Context, r *Run) error {
		consumer = r
		r.Own(func() error {
			close(cleanupStarted)
			<-release
			return nil
		})
		r.Service(key)
		return nil
	}, key))
	consumer.Fail(errors.New("fixture"))
	receive(t, cleanupStarted)
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("provider") }()
	select {
	case <-providerCleanup:
		t.Fatal("provider disposed while dependent still draining")
	case err := <-disableDone:
		t.Fatalf("disable bypassed draining consumer: %v", err)
	default:
	}
	if _, ok := m.Status("provider"); !ok {
		t.Fatal("graph did not answer while waiting for dependent")
	}
	close(release)
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	receive(t, providerCleanup)
}

func TestProviderWaitsForReplacementCandidateRollbackRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	providerCleanup := make(chan struct{})
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(providerCleanup); return nil })
		return export(ctx, r)
	}))
	key := Key{"provider", "value"}
	candidateCleanup, release := make(chan struct{}), make(chan struct{})
	var activations atomic.Int32
	register(t, m, fixture("consumer", func(ctx context.Context, r *Run) error {
		r.Service(key)
		activation := activations.Add(1)
		r.Own(func() error {
			if activation == 2 {
				close(candidateCleanup)
				<-release
			}
			return nil
		})
		return nil
	}, key))
	generation := state(t, m, "consumer", Active).Generation
	prepared, err := m.Prepare(t.Context(), "consumer", generation)
	if err != nil {
		t.Fatal(err)
	}
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("provider") }()
	receive(t, candidateCleanup)
	select {
	case <-providerCleanup:
		t.Fatal("provider disposed before replacement candidate rollback")
	default:
	}
	close(release)
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	receive(t, providerCleanup)
	if err := prepared.Commit(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatalf("retired candidate still committed: %v", err)
	}
}

func TestPausedParentRevokesLiveGenerationRegression(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	m := New(parent, nil)
	defer m.Close()
	disposed := make(chan struct{})
	var provider Service
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		r.Own(func() error { close(disposed); return nil })
		return export(ctx, r)
	}))
	register(t, m, fixture("consumer", func(ctx context.Context, r *Run) error {
		provider = r.Service(Key{"provider", "value"})
		return nil
	}, Key{"provider", "value"}))
	before := state(t, m, "provider", Active)
	cancel()
	receive(t, disposed)
	status, ok := m.Status("provider")
	if !ok || status.State != Failed || !status.Enabled || !errors.Is(status.Err, context.Canceled) {
		t.Fatalf("paused status: %+v %t", status, ok)
	}
	if provider.Available() {
		t.Fatal("paused service remained available")
	}
	if status.Generation == before.Generation {
		t.Fatal("paused generation remained current")
	}
}

func TestRemoveTombstonesSameIDUntilCleanupRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	definition := func(block bool) Definition {
		return Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			r.Own(func() error {
				if block {
					close(cleanupStarted)
					<-release
				}
				return nil
			})
			return nil
		}}
	}
	register(t, m, definition(true))
	old := state(t, m, "local", Active).Generation
	removeDone := make(chan error, 1)
	go func() { removeDone <- m.Remove("local") }()
	receive(t, cleanupStarted)
	if err := m.Register(t.Context(), definition(false), true); !errors.Is(err, ErrConflict) {
		t.Fatalf("same ID registered during removal: %v", err)
	}
	close(release)
	if err := receive(t, removeDone); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(t.Context(), definition(false), true); err != nil {
		t.Fatal(err)
	}
	if current := state(t, m, "local", Active); current.Generation == old {
		t.Fatal("replacement reused retired generation")
	}
}

func TestFailureDetachedRemoveKeepsImmediateReuseRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	cleanupStarted, release, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var old *Run
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		old = r
		r.Own(func() error {
			close(cleanupStarted)
			<-release
			close(cleaned)
			return nil
		})
		return nil
	}})
	generation := state(t, m, "local", Active).Generation
	old.Fail(errors.New("fixture"))
	receive(t, cleanupStarted)
	if err := m.Remove("local"); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(t.Context(), Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}, true); err != nil {
		t.Fatalf("same-ID registration blocked by unrelated failure chain: %v", err)
	}
	fresh := state(t, m, "local", Active)
	if fresh.Generation == generation {
		t.Fatal("replacement reused generation")
	}
	close(release)
	receive(t, cleaned)
	if after := state(t, m, "local", Active); after.Generation != fresh.Generation {
		t.Fatal("late old cleanup disturbed replacement")
	}
}

func TestFailCleanupErrorsAreObservableRegression(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleanup func() error
	}{
		{"error", func() error { return errCleanupRegression }},
		{"panic", func() error { panic(errCleanupRegression) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(t.Context(), nil)
			original := errors.New("original fault")
			released := make(chan struct{})
			var cleaned atomic.Int32
			var run *Run
			register(t, m, fixture("faulty", func(ctx context.Context, r *Run) error {
				run = r
				r.Own(func() error { close(released); return nil })
				r.Own(func() error { cleaned.Add(1); return tc.cleanup() })
				return nil
			}))
			run.Fail(original)
			receive(t, released)
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			status, ok := m.Status("faulty")
			if !ok || !errors.Is(status.Err, original) || !errors.Is(status.Err, errCleanupRegression) {
				t.Fatalf("cleanup fault not observable: %+v %t", status, ok)
			}
			if cleaned.Load() != 1 {
				t.Fatalf("cleanup replayed %d times", cleaned.Load())
			}
		})
	}
}

var errCleanupRegression = errors.New("cleanup sentinel")

func TestStagePreparedKeepsGraphResponsiveRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	blocked, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var calls atomic.Int32
	register(t, m, fixture("slow", func(ctx context.Context, r *Run) error {
		if err := export(ctx, r); err != nil {
			return err
		}
		return r.StagePrepared(func(ctx context.Context, prior *Run) (func(), func(context.Context, *Run) error, error) {
			if calls.Add(1) == 2 {
				close(blocked)
				<-release
			}
			return func() {}, func(context.Context, *Run) error { return nil }, nil
		}, nil)
	}))
	var otherRun *Run
	cleaned := make(chan struct{})
	register(t, m, fixture("other", func(ctx context.Context, r *Run) error {
		otherRun = r
		return r.Own(func() error { close(cleaned); return nil })
	}))
	var old Service
	register(t, m, fixture("consumer", func(ctx context.Context, r *Run) error {
		if old.provider == nil {
			old = r.Service(Key{"slow", "value"})
		}
		return nil
	}, Key{"slow", "value"}))
	before := state(t, m, "slow", Active)
	candidate, err := m.Prepare(t.Context(), "slow", before.Generation)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan error, 1)
	go func() { commitDone <- candidate.Commit(t.Context()) }()
	receive(t, blocked)
	done := make(chan error, 1)
	go func() {
		if s, ok := m.Status("other"); !ok || s.State != Active {
			t.Errorf("other status while publishing: %+v %t", s, ok)
		}
		leave, ok := otherRun.Enter()
		if !ok {
			t.Error("other Enter failed while publishing")
		} else {
			leave()
		}
		otherRun.Fail(errors.New("other fault"))
		done <- m.Register(t.Context(), Definition{ID: "third", Version: "1", Source: Native, Activate: func(context.Context, *Run) error { return nil }}, true)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("graph blocked during publication preparation")
	}
	receive(t, cleaned)
	if s, _ := m.Status("other"); s.State != Failed {
		t.Fatalf("other fault not applied: %+v", s)
	}
	releaseOnce()
	if err := receive(t, commitDone); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Call(t.Context(), nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("old handle survived replacement: %v", err)
	}
	after := state(t, m, "slow", Active)
	if after.Generation == before.Generation {
		t.Fatal("replacement reused generation")
	}
}

func TestStageCommitIsAtomicWithCancellationRegression(t *testing.T) {
	t.Run("cancel-before-publish-keeps-old-generation", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		var published atomic.Int32
		register(t, m, fixture("slow", func(ctx context.Context, r *Run) error {
			if err := export(ctx, r); err != nil {
				return err
			}
			return r.Stage(func(context.Context, *Run) error {
				published.Add(1)
				return nil
			}, nil)
		}))
		var old Service
		register(t, m, fixture("consumer", func(_ context.Context, r *Run) error {
			old = r.Service(Key{"slow", "value"})
			return nil
		}, Key{"slow", "value"}))
		before := state(t, m, "slow", Active)
		beforeCalls := published.Load()
		candidate, err := m.Prepare(t.Context(), "slow", before.Generation)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := candidate.Commit(ctx); err == nil {
			t.Fatal("canceled commit succeeded")
		}
		if published.Load() != beforeCalls {
			t.Fatal("canceled commit invoked publication")
		}
		if after := state(t, m, "slow", Active); after.Generation != before.Generation {
			t.Fatalf("canceled publication replaced generation: %+v", after)
		}
		if value, err := old.Call(t.Context(), nil); err != nil || value == nil {
			t.Fatalf("old service was invalidated by canceled publication: %v %v", value, err)
		}
	})
	t.Run("cancel-during-publish-keeps-new-generation", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		var cancel context.CancelFunc
		var calls atomic.Int32
		var cleanups atomic.Int32
		register(t, m, fixture("slow", func(ctx context.Context, r *Run) error {
			r.Own(func() error { cleanups.Add(1); return nil })
			if err := export(ctx, r); err != nil {
				return err
			}
			return r.Stage(func(context.Context, *Run) error {
				if calls.Add(1) == 2 {
					cancel()
				}
				return nil
			}, nil)
		}))
		var old Service
		register(t, m, fixture("consumer", func(_ context.Context, r *Run) error {
			if old.provider == nil {
				old = r.Service(Key{"slow", "value"})
			}
			return nil
		}, Key{"slow", "value"}))
		before := state(t, m, "slow", Active)
		candidate, err := m.Prepare(t.Context(), "slow", before.Generation)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		cancel = stop
		if err := candidate.Commit(ctx); err != nil {
			t.Fatalf("cancellation after publication aborted the replacement: %v", err)
		}
		after := state(t, m, "slow", Active)
		if after.Generation == before.Generation || after.Generation != candidate.Generation {
			t.Fatalf("replacement was not published: before=%+v after=%+v", before, after)
		}
		if cleanups.Load() != 1 {
			t.Fatalf("expected only the old generation to be cleaned, got %d", cleanups.Load())
		}
		if _, err := old.Call(t.Context(), nil); !errors.Is(err, ErrRetired) {
			t.Fatalf("old handle survived atomic replacement: %v", err)
		}
		if !candidate.Active() {
			t.Fatal("published candidate remained inactive")
		}
	})
	t.Run("publish-holds-graph-atomically", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		entered, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		defer releaseOnce()
		var calls atomic.Int32
		register(t, m, fixture("slow", func(ctx context.Context, r *Run) error {
			if err := export(ctx, r); err != nil {
				return err
			}
			return r.Stage(func(context.Context, *Run) error {
				if calls.Add(1) == 2 {
					close(entered)
					<-release
				}
				return nil
			}, nil)
		}))
		before := state(t, m, "slow", Active)
		candidate, err := m.Prepare(t.Context(), "slow", before.Generation)
		if err != nil {
			t.Fatal(err)
		}
		commitDone := make(chan error, 1)
		go func() { commitDone <- candidate.Commit(t.Context()) }()
		receive(t, entered)
		statusDone := make(chan struct{})
		go func() {
			_, _ = m.Status("slow")
			close(statusDone)
		}()
		select {
		case <-statusDone:
			t.Fatal("graph query completed while ordinary Stage publication was in flight")
		case <-time.After(200 * time.Millisecond):
		}
		releaseOnce()
		if err := receive(t, commitDone); err != nil {
			t.Fatal(err)
		}
		receive(t, statusDone)
	})
}

func TestProviderDisableInsideDrainingConsumerCleanupRegression(t *testing.T) {
	m := New(t.Context(), nil)
	providerCleanup := make(chan struct{})
	var providerCleanups atomic.Int32
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		r.Own(func() error {
			providerCleanups.Add(1)
			close(providerCleanup)
			return nil
		})
		return export(ctx, r)
	}))
	nestedStarted, nestedReturned := make(chan struct{}), make(chan struct{})
	allowConsumerFinish := make(chan struct{})
	nestedErr := make(chan error, 1)
	consumerDone := make(chan error, 1)
	register(t, m, fixture("consumer", func(_ context.Context, r *Run) error {
		r.Service(Key{"provider", "value"})
		return r.Own(func() error {
			close(nestedStarted)
			nestedErr <- m.Disable("provider")
			close(nestedReturned)
			<-allowConsumerFinish
			return nil
		})
	}, Key{"provider", "value"}))
	go func() { consumerDone <- m.Disable("consumer") }()
	receive(t, nestedStarted)
	receive(t, nestedReturned)
	if err := receive(t, nestedErr); err != nil {
		t.Fatalf("nested provider disable failed: %v", err)
	}
	select {
	case <-providerCleanup:
		t.Fatal("provider disposed while consumer cleanup was still running")
	default:
	}
	if status, ok := m.Status("provider"); !ok || status.Enabled {
		t.Fatalf("provider intent was not cleared: %+v %t", status, ok)
	}
	if status, ok := m.Status("consumer"); !ok || status.Enabled {
		t.Fatalf("consumer intent was not cleared: %+v %t", status, ok)
	}
	close(allowConsumerFinish)
	if err := receive(t, consumerDone); err != nil {
		t.Fatal(err)
	}
	receive(t, providerCleanup)
	if providerCleanups.Load() != 1 {
		t.Fatalf("provider cleanup ran %d times", providerCleanups.Load())
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDisableDrainingTombstonesSameIDRegression(t *testing.T) {
	m := New(t.Context(), nil)
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	definition := func(block bool) Definition {
		return Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			r.Own(func() error {
				if block {
					close(cleanupStarted)
					<-release
				}
				return nil
			})
			return nil
		}}
	}
	register(t, m, definition(true))
	old := state(t, m, "local", Active).Generation
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("local") }()
	receive(t, cleanupStarted)
	if err := m.Remove("local"); err != nil {
		t.Fatalf("removing draining slot failed: %v", err)
	}
	if err := m.Register(t.Context(), definition(false), true); !errors.Is(err, ErrConflict) {
		t.Fatalf("same ID registered while normal drain was active: %v", err)
	}
	releaseOnce()
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	if err := m.Register(t.Context(), definition(false), true); err != nil {
		t.Fatalf("registration after drain completion failed: %v", err)
	}
	if fresh := state(t, m, "local", Active); fresh.Generation == old {
		t.Fatal("replacement reused retired generation")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFailCleanupDiagnosticSurvivesRemoveReuseRegression(t *testing.T) {
	m := New(t.Context(), nil)
	cleanupStarted, release, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var old *Run
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		old = r
		r.Own(func() error {
			close(cleanupStarted)
			<-release
			close(cleaned)
			return errCleanupRegression
		})
		return nil
	}})
	old.Fail(errors.New("original fault"))
	receive(t, cleanupStarted)
	if err := m.Remove("local"); err != nil {
		t.Fatal(err)
	}
	fresh := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
	if err := m.Register(t.Context(), fresh, true); err != nil {
		t.Fatalf("fast reuse after failure detached cleanup failed: %v", err)
	}
	replacement := state(t, m, "local", Active)
	if status, ok := m.Status("local"); !ok || status.Err != nil {
		t.Fatalf("replacement inherited old cleanup diagnostic: %+v %t", status, ok)
	}
	releaseOnce()
	receive(t, cleaned)
	m.pending.Wait()
	if old.finishErr == nil || !errors.Is(old.finishErr, errCleanupRegression) {
		t.Fatalf("old run did not retain cleanup diagnostic: %v", old.finishErr)
	}
	if old.owner.failure == nil || !errors.Is(old.owner.failure, errCleanupRegression) {
		t.Fatalf("removed slot did not preserve cleanup diagnostic: %v", old.owner.failure)
	}
	if old.owner.cleanupErr == nil || !errors.Is(old.owner.cleanupErr, errCleanupRegression) {
		t.Fatalf("removed slot cleanup diagnostic was lost: %v", old.owner.cleanupErr)
	}
	if status, ok := m.Status("local"); !ok || status.State != Active || status.Err != nil || status.Generation != replacement.Generation {
		t.Fatalf("late old cleanup disturbed replacement: %+v %t", status, ok)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFailCleanupDiagnosticDoesNotPolluteReenableRegression(t *testing.T) {
	m := New(t.Context(), nil)
	cleanupStarted, release, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var old *Run
	var cleanups atomic.Int32
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		if old == nil {
			old = r
		}
		r.Own(func() error {
			cleanups.Add(1)
			if r == old {
				close(cleanupStarted)
				<-release
				close(cleaned)
				return errCleanupRegression
			}
			return nil
		})
		return nil
	}})
	oldGen := state(t, m, "local", Active).Generation
	old.Fail(errors.New("original fault"))
	receive(t, cleanupStarted)
	if err := m.Enable(t.Context(), "local"); err != nil {
		t.Fatalf("enable during old cleanup failed: %v", err)
	}
	releaseOnce()
	receive(t, cleaned)
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := m.Status("local")
		if ok && status.State == Active && status.Generation != oldGen {
			if status.Err != nil || old.owner.failure != nil {
				t.Fatalf("old cleanup error polluted replacement: %+v failure=%v", status, old.owner.failure)
			}
			if old.owner.cleanupErr == nil || !errors.Is(old.owner.cleanupErr, errCleanupRegression) {
				t.Fatalf("old cleanup diagnostic was lost: %v", old.owner.cleanupErr)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reenable was blocked by old cleanup diagnostic: %+v %t", status, ok)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if old.finishErr == nil || !errors.Is(old.finishErr, errCleanupRegression) {
		t.Fatalf("old cleanup diagnostic was lost: %v", old.finishErr)
	}
	if cleanups.Load() != 1 {
		t.Fatalf("expected old cleanup exactly once, got %d", cleanups.Load())
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if cleanups.Load() != 2 {
		t.Fatalf("expected exactly one cleanup per generation, got %d", cleanups.Load())
	}
}
