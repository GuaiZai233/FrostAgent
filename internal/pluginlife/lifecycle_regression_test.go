package pluginlife

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitManagerStatus(t *testing.T, m *Manager, id string, ready func(Status) bool) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := m.Status(id)
		if ok && ready(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s status: %+v %t", id, status, ok)
		}
		time.Sleep(time.Millisecond)
	}
}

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

func TestDisableProviderWaitsForDrainingConsumerCleanupRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	providerKey := Key{"provider", "value"}
	providerCleanup := make(chan struct{})
	var providerCleanups atomic.Int32
	register(t, m, fixture("provider", func(ctx context.Context, r *Run) error {
		if err := r.Own(func() error {
			providerCleanups.Add(1)
			close(providerCleanup)
			return nil
		}); err != nil {
			return err
		}
		return export(ctx, r)
	}))
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var providerService Service
	var consumerCleanups atomic.Int32
	register(t, m, fixture("consumer", func(_ context.Context, r *Run) error {
		providerService = r.Service(providerKey)
		return r.Own(func() error {
			consumerCleanups.Add(1)
			close(cleanupStarted)
			<-release
			return nil
		})
	}, providerKey))
	providerBefore := state(t, m, "provider", Active)
	if !providerService.Available() {
		t.Fatal("fixture provider service unavailable before disable")
	}
	consumerDone := make(chan error, 1)
	go func() { consumerDone <- m.Disable("consumer") }()
	receive(t, cleanupStarted)
	if providerService.Available() {
		t.Fatal("draining consumer generation remained available")
	}
	providerDisableDone := make(chan error, 1)
	go func() { providerDisableDone <- m.Disable("provider") }()
	waitManagerStatus(t, m, "provider", func(s Status) bool {
		return !s.Enabled && s.State == Disabled
	})
	if status, ok := m.Status("provider"); !ok || status.Generation == providerBefore.Generation || status.Generation != 0 {
		t.Fatalf("upstream provider was not revoked: %+v %t", status, ok)
	}
	if providerService.Available() {
		t.Fatal("disabled upstream provider service remained available")
	}
	if status, ok := m.Status("consumer"); !ok || status.Enabled || status.State != Disabled {
		t.Fatalf("draining consumer intent changed: %+v %t", status, ok)
	}
	select {
	case err := <-providerDisableDone:
		t.Fatalf("provider disable returned before consumer cleanup finished: %v", err)
	default:
	}
	select {
	case <-providerCleanup:
		t.Fatal("provider disposed before consumer cleanup finished")
	default:
	}
	select {
	case err := <-consumerDone:
		t.Fatalf("consumer disable returned before cleanup finished: %v", err)
	default:
	}
	// Graph queries remain responsive while the upstream disable waits on its
	// dependent's cleanup barrier.
	if _, ok := m.Status("provider"); !ok {
		t.Fatal("provider status unavailable while waiting for consumer cleanup")
	}
	releaseOnce()
	if err := receive(t, consumerDone); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, providerDisableDone); err != nil {
		t.Fatal(err)
	}
	receive(t, providerCleanup)
	if providerCleanups.Load() != 1 || consumerCleanups.Load() != 1 {
		t.Fatalf("unexpected cleanup counts: provider=%d consumer=%d", providerCleanups.Load(), consumerCleanups.Load())
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if providerCleanups.Load() != 1 || consumerCleanups.Load() != 1 {
		t.Fatalf("cleanup replayed on close: provider=%d consumer=%d", providerCleanups.Load(), consumerCleanups.Load())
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
	diagnostic := make(chan error, 2)
	var old *Run
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		old = r
		if err := r.Own(func() error {
			close(cleanupStarted)
			<-release
			close(cleaned)
			return errCleanupRegression
		}); err != nil {
			return err
		}
		return r.Stage(func(context.Context, *Run) error { return nil }, func(err error) {
			diagnostic <- err
		})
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
	select {
	case err := <-diagnostic:
		if !errors.Is(err, errCleanupRegression) {
			t.Fatalf("host diagnostic lost cleanup sentinel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host diagnostic did not observe old cleanup failure")
	}
	select {
	case err := <-diagnostic:
		t.Fatalf("old cleanup diagnostic replayed: %v", err)
	case <-time.After(50 * time.Millisecond):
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
	diagnostic := make(chan error, 2)
	var old *Run
	var cleanups atomic.Int32
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		if old == nil {
			old = r
		}
		if err := r.Own(func() error {
			cleanups.Add(1)
			if r == old {
				close(cleanupStarted)
				<-release
				close(cleaned)
				return errCleanupRegression
			}
			return nil
		}); err != nil {
			return err
		}
		return r.Stage(func(context.Context, *Run) error { return nil }, func(err error) {
			diagnostic <- err
		})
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
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reenable was blocked by old cleanup diagnostic: %+v %t", status, ok)
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case err := <-diagnostic:
		if !errors.Is(err, errCleanupRegression) {
			t.Fatalf("old cleanup diagnostic was lost: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host diagnostic did not observe old cleanup failure")
	}
	select {
	case err := <-diagnostic:
		t.Fatalf("old cleanup diagnostic replayed: %v", err)
	case <-time.After(50 * time.Millisecond):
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

func TestConcurrentDisableWaitsForTransitiveLeafCleanupRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	aKey, bKey := Key{"a", "value"}, Key{"b", "value"}
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	order := make(chan string, 3)
	aCleaned, bCleaned := make(chan struct{}), make(chan struct{})
	var aCleanups, bCleanups, cCleanups atomic.Int32
	var aActivations, bActivations atomic.Int32
	var aService Service
	register(t, m, fixture("a", func(ctx context.Context, r *Run) error {
		if err := r.Own(func() error {
			aCleanups.Add(1)
			if aActivations.Add(1) == 1 {
				order <- "a"
				close(aCleaned)
			}
			return nil
		}); err != nil {
			return err
		}
		return export(ctx, r)
	}))
	register(t, m, fixture("b", func(ctx context.Context, r *Run) error {
		aService = r.Service(aKey)
		if err := r.Own(func() error {
			bCleanups.Add(1)
			if bActivations.Add(1) == 1 {
				order <- "b"
				close(bCleaned)
			}
			return nil
		}); err != nil {
			return err
		}
		return r.Provide("value", func(context.Context, any) (any, error) { return "b", nil })
	}, aKey))
	register(t, m, fixture("c", func(_ context.Context, r *Run) error {
		r.Service(bKey)
		return r.Own(func() error {
			cCleanups.Add(1)
			order <- "c"
			close(cleanupStarted)
			<-release
			return nil
		})
	}, bKey))
	oldA := state(t, m, "a", Active)
	oldB := state(t, m, "b", Active)
	oldC := state(t, m, "c", Active)
	if !aService.Available() {
		t.Fatal("fixture provider service unavailable before disable")
	}
	leafDisableDone := make(chan error, 1)
	go func() { leafDisableDone <- m.Disable("c") }()
	receive(t, cleanupStarted)
	if !aService.Available() {
		// The leaf cleanup alone must not disturb its providers.
		t.Fatal("leaf disable revoked provider service early")
	}
	if status, ok := m.Status("c"); !ok || status.Enabled || status.State != Disabled || status.Generation != 0 {
		t.Fatalf("leaf was not revoked: %+v %t", status, ok)
	}
	if status := state(t, m, "a", Active); status.Generation != oldA.Generation {
		t.Fatalf("provider changed before host disable: %+v", status)
	}
	if status := state(t, m, "b", Active); status.Generation != oldB.Generation {
		t.Fatalf("middle changed before host disable: %+v", status)
	}
	providerDisableDone := make(chan error, 1)
	go func() { providerDisableDone <- m.Disable("a") }()
	waitManagerStatus(t, m, "a", func(s Status) bool {
		return !s.Enabled && s.State == Disabled
	})
	middle := waitManagerStatus(t, m, "b", func(s Status) bool {
		return s.State == Waiting
	})
	if !middle.Enabled || middle.Generation != 0 {
		t.Fatalf("dependent intent was lost during provider disable: %+v", middle)
	}
	if aService.Available() {
		t.Fatal("disabled upstream service remained available")
	}
	if status, ok := m.Status("a"); !ok || status.Enabled || status.State != Disabled || status.Generation != 0 {
		t.Fatalf("upstream provider was not revoked: %+v %t", status, ok)
	}
	select {
	case err := <-providerDisableDone:
		t.Fatalf("transitive provider disable returned before leaf cleanup finished: %v", err)
	default:
	}
	select {
	case <-aCleaned:
		t.Fatal("upstream provider disposed while leaf cleanup was running")
	default:
	}
	select {
	case <-bCleaned:
		t.Fatal("middle dependent disposed while leaf cleanup was running")
	default:
	}
	releaseOnce()
	if err := receive(t, leafDisableDone); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, providerDisableDone); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"c", "b", "a"} {
		if got := receive(t, order); got != want {
			t.Fatalf("cleanup order: got %q, want %q", got, want)
		}
	}
	if aCleanups.Load() != 1 || bCleanups.Load() != 1 || cCleanups.Load() != 1 {
		t.Fatalf("unexpected cleanup counts: a=%d b=%d c=%d", aCleanups.Load(), bCleanups.Load(), cCleanups.Load())
	}
	if status, ok := m.Status("a"); !ok || status.Enabled || status.State != Disabled {
		t.Fatalf("provider after cleanup: %+v %t", status, ok)
	}
	if status, ok := m.Status("b"); !ok || !status.Enabled || status.State != Waiting {
		t.Fatalf("dependent after cleanup: %+v %t", status, ok)
	}
	if status, ok := m.Status("c"); !ok || status.Enabled || status.State != Disabled || status.Generation != 0 {
		t.Fatalf("disabled leaf after cleanup: %+v %t", status, ok)
	}
	if err := m.Enable(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	restoredA := state(t, m, "a", Active)
	restoredB := state(t, m, "b", Active)
	if restoredA.Generation == oldA.Generation || restoredB.Generation == oldB.Generation {
		t.Fatalf("restore reused retired generations: a=%+v b=%+v", restoredA, restoredB)
	}
	if restoredC, ok := m.Status("c"); !ok || restoredC.Enabled || restoredC.State != Disabled || restoredC.Generation == oldC.Generation {
		t.Fatalf("restore activated explicitly disabled leaf: %+v %t", restoredC, ok)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if aCleanups.Load() != 2 || bCleanups.Load() != 2 || cCleanups.Load() != 1 {
		t.Fatalf("cleanup replay or loss across restore: a=%d b=%d c=%d", aCleanups.Load(), bCleanups.Load(), cCleanups.Load())
	}
}

func TestConcurrentDisableCleanupErrorVisibleOnceRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	aKey, bKey := Key{"a", "value"}, Key{"b", "value"}
	diagnostic := make(chan error, 2)
	var aCleanups, bCleanups, cCleanups atomic.Int32
	register(t, m, fixture("a", func(ctx context.Context, r *Run) error {
		if err := r.Own(func() error {
			aCleanups.Add(1)
			return errCleanupRegression
		}); err != nil {
			return err
		}
		if err := export(ctx, r); err != nil {
			return err
		}
		return r.Stage(func(context.Context, *Run) error { return nil }, func(err error) {
			_, _ = m.Status("a")
			diagnostic <- err
		})
	}))
	register(t, m, fixture("b", func(ctx context.Context, r *Run) error {
		r.Service(aKey)
		if err := r.Own(func() error {
			bCleanups.Add(1)
			return nil
		}); err != nil {
			return err
		}
		return r.Provide("value", func(context.Context, any) (any, error) { return "b", nil })
	}, aKey))
	register(t, m, fixture("c", func(_ context.Context, r *Run) error {
		r.Service(bKey)
		return r.Own(func() error {
			cCleanups.Add(1)
			close(cleanupStarted)
			<-release
			return nil
		})
	}, bKey))
	leafDisableDone := make(chan error, 1)
	go func() { leafDisableDone <- m.Disable("c") }()
	receive(t, cleanupStarted)
	providerDisableDone := make(chan error, 1)
	go func() { providerDisableDone <- m.Disable("a") }()
	waitManagerStatus(t, m, "a", func(s Status) bool {
		return !s.Enabled && s.State == Disabled
	})
	middle := waitManagerStatus(t, m, "b", func(s Status) bool {
		return s.State == Waiting
	})
	if !middle.Enabled {
		t.Fatalf("dependent intent was lost during provider disable: %+v", middle)
	}
	select {
	case err := <-providerDisableDone:
		t.Fatalf("provider disable returned before leaf cleanup finished: %v", err)
	default:
	}
	select {
	case err := <-diagnostic:
		t.Fatalf("cleanup diagnostic arrived before cleanup: %v", err)
	default:
	}
	if aCleanups.Load() != 0 || bCleanups.Load() != 0 || cCleanups.Load() != 1 {
		t.Fatalf("cleanup ran early: a=%d b=%d c=%d", aCleanups.Load(), bCleanups.Load(), cCleanups.Load())
	}
	releaseOnce()
	if err := receive(t, leafDisableDone); err != nil {
		t.Fatal(err)
	}
	providerErr := receive(t, providerDisableDone)
	if !errors.Is(providerErr, errCleanupRegression) {
		t.Fatalf("host disable did not surface cleanup failure: %v", providerErr)
	}
	select {
	case err := <-diagnostic:
		if !errors.Is(err, errCleanupRegression) {
			t.Fatalf("host diagnostic lost cleanup sentinel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host diagnostic did not observe cleanup failure")
	}
	if aCleanups.Load() != 1 || bCleanups.Load() != 1 || cCleanups.Load() != 1 {
		t.Fatalf("unexpected cleanup counts: a=%d b=%d c=%d", aCleanups.Load(), bCleanups.Load(), cCleanups.Load())
	}
	if status, ok := m.Status("a"); !ok || status.Enabled || status.State != Disabled {
		t.Fatalf("provider after failed cleanup: %+v %t", status, ok)
	}
	if status, ok := m.Status("b"); !ok || !status.Enabled || status.State != Waiting {
		t.Fatalf("dependent after failed cleanup: %+v %t", status, ok)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-diagnostic:
		t.Fatalf("cleanup diagnostic replayed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if aCleanups.Load() != 1 || bCleanups.Load() != 1 || cCleanups.Load() != 1 {
		t.Fatalf("cleanup replayed on close: a=%d b=%d c=%d", aCleanups.Load(), bCleanups.Load(), cCleanups.Load())
	}
}

func TestMixedGenerationRemoveKeepsNormalTombstoneRegression(t *testing.T) {
	m := New(t.Context(), nil)
	blocked, release, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var activations atomic.Int32
	definition := Definition{ID: "local", Version: "1", Source: Local, Activate: func(_ context.Context, r *Run) error {
		generation := activations.Add(1)
		return r.Own(func() error {
			if generation == 1 {
				close(blocked)
				<-release
				close(cleaned)
			}
			return nil
		})
	}}
	register(t, m, definition)
	first := state(t, m, "local", Active)
	candidate, err := m.Prepare(t.Context(), "local", first.Generation)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan error, 1)
	go func() { commitDone <- candidate.Commit(t.Context()) }()
	receive(t, blocked)
	if current := state(t, m, "local", Active); current.Generation != candidate.Generation {
		t.Fatalf("replacement was not published: %+v", current)
	}
	candidate.Fail(errors.New("replacement fault"))
	deadline := time.Now().Add(3 * time.Second)
	for {
		m.mu.Lock()
		_, draining := m.runs[candidate]
		m.mu.Unlock()
		if !draining {
			break
		}
		if time.Now().After(deadline) {
			releaseOnce()
			t.Fatal("failed replacement cleanup did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if err := m.Remove("local"); err != nil {
		releaseOnce()
		t.Fatal(err)
	}
	replacement := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
	if err := m.Register(t.Context(), replacement, true); !errors.Is(err, ErrConflict) {
		releaseOnce()
		t.Fatalf("same-ID registration bypassed normal draining generation: %v", err)
	}
	releaseOnce()
	receive(t, cleaned)
	if err := receive(t, commitDone); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if err := m.Register(t.Context(), replacement, true); err == nil {
			break
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("same-ID registration stayed blocked after normal cleanup")
		}
		time.Sleep(time.Millisecond)
	}
	if fresh := state(t, m, "local", Active); fresh.Generation == candidate.Generation {
		t.Fatal("replacement reused retired generation")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFailCleanupDiagnosticReachesHostOutsideLockRegression(t *testing.T) {
	m := New(t.Context(), nil)
	cleanupStarted, release, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	diagnostic := make(chan error, 2)
	statusVisible := make(chan bool, 1)
	var old *Run
	register(t, m, Definition{ID: "local", Version: "1", Source: Local, Activate: func(_ context.Context, r *Run) error {
		old = r
		if err := r.Own(func() error {
			close(cleanupStarted)
			<-release
			close(cleaned)
			return errCleanupRegression
		}); err != nil {
			return err
		}
		return r.Stage(func(context.Context, *Run) error { return nil }, func(err error) {
			diagnostic <- err
			status, _ := m.Status("local")
			statusVisible <- status.State == Active
		})
	}})
	old.Fail(errors.New("original fault"))
	receive(t, cleanupStarted)
	if err := m.Remove("local"); err != nil {
		releaseOnce()
		t.Fatal(err)
	}
	releaseOnce()
	receive(t, cleaned)
	select {
	case err := <-diagnostic:
		if !errors.Is(err, errCleanupRegression) {
			t.Fatalf("host diagnostic did not preserve cleanup error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host diagnostic callback did not observe old cleanup failure")
	}
	select {
	case <-statusVisible:
	case <-time.After(3 * time.Second):
		t.Fatal("diagnostic callback deadlocked on manager lock")
	}
	select {
	case err := <-diagnostic:
		t.Fatalf("old cleanup diagnostic replayed: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if status, ok := m.Status("local"); ok {
		t.Fatalf("removed slot is still visible: %+v", status)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireManagerPending(t *testing.T, ch <-chan error, what string) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("%s returned before candidate rollback completed: %v", what, err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestDisableWaitsForUnpublishedCandidateRollbackRegression(t *testing.T) {
	t.Run("initializing", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated, canceled := make(chan struct{}), make(chan struct{})
		releaseActivation := make(chan struct{})
		releaseActivationOnce := sync.OnceFunc(func() { close(releaseActivation) })
		defer releaseActivationOnce()
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, cleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			if activations.Add(1) != 1 {
				return nil
			}
			close(activated)
			<-ctx.Done()
			close(canceled)
			<-releaseActivation
			return r.Own(func() error {
				cleanups.Add(1)
				close(cleanupStarted)
				<-releaseCleanup
				return nil
			})
		}}
		registerDone := make(chan error, 1)
		go func() { registerDone <- m.Register(t.Context(), d, true) }()
		receive(t, activated)
		disableDone := make(chan error, 1)
		go func() { disableDone <- m.Disable("local") }()
		receive(t, canceled)
		requireManagerPending(t, disableDone, "disable")
		releaseActivationOnce()
		receive(t, cleanupStarted)
		requireManagerPending(t, disableDone, "disable")
		if status, ok := m.Status("local"); !ok || status.Enabled || status.State != Disabled {
			t.Fatalf("initializing candidate was not revoked: %+v %t", status, ok)
		}
		releaseCleanupOnce()
		if err := receive(t, disableDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, registerDone); !errors.Is(err, ErrRetired) {
			t.Fatalf("initializing registration after disable: %v", err)
		}
		if cleanups.Load() != 1 {
			t.Fatalf("candidate cleanup ran %d times", cleanups.Load())
		}
		if err := m.Enable(t.Context(), "local"); err != nil {
			t.Fatal(err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if cleanups.Load() != 1 {
			t.Fatalf("candidate cleanup replayed: %d", cleanups.Load())
		}
	})

	t.Run("reloading", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated, canceled := make(chan struct{}), make(chan struct{})
		releaseActivation := make(chan struct{})
		releaseActivationOnce := sync.OnceFunc(func() { close(releaseActivation) })
		defer releaseActivationOnce()
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, oldCleanups, candidateCleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			switch activations.Add(1) {
			case 1:
				return r.Own(func() error { oldCleanups.Add(1); return nil })
			case 2:
				close(activated)
				<-ctx.Done()
				close(canceled)
				<-releaseActivation
				return r.Own(func() error {
					candidateCleanups.Add(1)
					close(cleanupStarted)
					<-releaseCleanup
					return nil
				})
			default:
				return nil
			}
		}}
		register(t, m, d)
		old := state(t, m, "local", Active)
		prepareDone := make(chan error, 1)
		go func() {
			_, err := m.Prepare(t.Context(), "local", old.Generation)
			prepareDone <- err
		}()
		receive(t, activated)
		disableDone := make(chan error, 1)
		go func() { disableDone <- m.Disable("local") }()
		receive(t, canceled)
		requireManagerPending(t, disableDone, "disable")
		releaseActivationOnce()
		receive(t, cleanupStarted)
		requireManagerPending(t, disableDone, "disable")
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup counts while blocked: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
		releaseCleanupOnce()
		if err := receive(t, disableDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, prepareDone); !errors.Is(err, ErrRetired) {
			t.Fatalf("reloading candidate after disable: %v", err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup counts after disable: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
		state(t, m, "local", Disabled)
		if err := m.Enable(t.Context(), "local"); err != nil {
			t.Fatal(err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup replayed on close: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
	})

	t.Run("aborting", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated := make(chan struct{})
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, oldCleanups, candidateCleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			switch activations.Add(1) {
			case 1:
				return r.Own(func() error { oldCleanups.Add(1); return nil })
			case 2:
				if err := r.Own(func() error {
					candidateCleanups.Add(1)
					close(cleanupStarted)
					<-releaseCleanup
					return nil
				}); err != nil {
					return err
				}
				close(activated)
				<-ctx.Done()
				return ctx.Err()
			default:
				return nil
			}
		}}
		register(t, m, d)
		old := state(t, m, "local", Active)
		prepareCtx, cancelPrepare := context.WithCancel(t.Context())
		defer cancelPrepare()
		prepareDone := make(chan error, 1)
		go func() {
			_, err := m.Prepare(prepareCtx, "local", old.Generation)
			prepareDone <- err
		}()
		receive(t, activated)
		cancelPrepare()
		receive(t, cleanupStarted)
		disableDone := make(chan error, 1)
		go func() { disableDone <- m.Disable("local") }()
		requireManagerPending(t, disableDone, "disable")
		releaseCleanupOnce()
		if err := receive(t, disableDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, prepareDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("aborting candidate result: %v", err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup counts after aborting disable: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
		state(t, m, "local", Disabled)
		if err := m.Enable(t.Context(), "local"); err != nil {
			t.Fatal(err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup replayed on close: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
	})
}

func TestRemoveWaitsForAbortingCandidateRollbackRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	activated := make(chan struct{})
	cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
	releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
	defer releaseCleanupOnce()
	var activations, oldCleanups, candidateCleanups atomic.Int32
	d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
		switch activations.Add(1) {
		case 1:
			return r.Own(func() error { oldCleanups.Add(1); return nil })
		case 2:
			if err := r.Own(func() error {
				candidateCleanups.Add(1)
				close(cleanupStarted)
				<-releaseCleanup
				return nil
			}); err != nil {
				return err
			}
			close(activated)
			<-ctx.Done()
			return ctx.Err()
		default:
			return nil
		}
	}}
	register(t, m, d)
	old := state(t, m, "local", Active)
	prepareCtx, cancelPrepare := context.WithCancel(t.Context())
	defer cancelPrepare()
	prepareDone := make(chan error, 1)
	go func() {
		_, err := m.Prepare(prepareCtx, "local", old.Generation)
		prepareDone <- err
	}()
	receive(t, activated)
	cancelPrepare()
	receive(t, cleanupStarted)
	removeDone := make(chan error, 1)
	go func() { removeDone <- m.Remove("local") }()
	requireManagerPending(t, removeDone, "remove")
	replacement := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
	if err := m.Register(t.Context(), replacement, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-ID registration bypassed removing candidate: %v", err)
	}
	releaseCleanupOnce()
	if err := receive(t, removeDone); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, prepareDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("aborting candidate result: %v", err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup counts after remove: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
	if err := m.Register(t.Context(), replacement, true); err != nil {
		t.Fatalf("same-ID registration after candidate rollback: %v", err)
	}
	if fresh := state(t, m, "local", Active); fresh.Generation == old.Generation {
		t.Fatal("replacement reused retired generation")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup replayed on close: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
}

func TestRemoveDeferredWaitsForUnpublishedCandidateRollbackRegression(t *testing.T) {
	t.Run("activating", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated, canceled := make(chan struct{}), make(chan struct{})
		releaseActivation := make(chan struct{})
		releaseActivationOnce := sync.OnceFunc(func() { close(releaseActivation) })
		defer releaseActivationOnce()
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, cleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			if activations.Add(1) != 1 {
				return nil
			}
			close(activated)
			<-ctx.Done()
			close(canceled)
			<-releaseActivation
			return r.Own(func() error {
				cleanups.Add(1)
				close(cleanupStarted)
				<-releaseCleanup
				return nil
			})
		}}
		registerDone := make(chan error, 1)
		go func() { registerDone <- m.Register(t.Context(), d, true) }()
		receive(t, activated)
		cleanup, err := m.RemoveDeferred("local")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := m.Status("local"); ok {
			t.Fatal("removed slot remained visible")
		}
		cleanupDone := make(chan error, 1)
		go func() { cleanupDone <- cleanup() }()
		receive(t, canceled)
		releaseActivationOnce()
		receive(t, cleanupStarted)
		requireManagerPending(t, cleanupDone, "remove cleanup")
		replacement := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
		if err := m.Register(t.Context(), replacement, true); !errors.Is(err, ErrConflict) {
			t.Fatalf("same-ID registration bypassed rollback tombstone: %v", err)
		}
		releaseCleanupOnce()
		if err := receive(t, cleanupDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, registerDone); !errors.Is(err, ErrRetired) {
			t.Fatalf("initializing registration after removal: %v", err)
		}
		if err := m.Register(t.Context(), replacement, true); err != nil {
			t.Fatalf("same-ID registration after rollback: %v", err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if cleanups.Load() != 1 {
			t.Fatalf("candidate cleanup replayed: %d", cleanups.Load())
		}
	})

	t.Run("reloading", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated, canceled := make(chan struct{}), make(chan struct{})
		releaseActivation := make(chan struct{})
		releaseActivationOnce := sync.OnceFunc(func() { close(releaseActivation) })
		defer releaseActivationOnce()
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, oldCleanups, candidateCleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			switch activations.Add(1) {
			case 1:
				return r.Own(func() error { oldCleanups.Add(1); return nil })
			case 2:
				close(activated)
				<-ctx.Done()
				close(canceled)
				<-releaseActivation
				return r.Own(func() error {
					candidateCleanups.Add(1)
					close(cleanupStarted)
					<-releaseCleanup
					return nil
				})
			default:
				return nil
			}
		}}
		register(t, m, d)
		old := state(t, m, "local", Active)
		prepareDone := make(chan error, 1)
		go func() {
			_, err := m.Prepare(t.Context(), "local", old.Generation)
			prepareDone <- err
		}()
		receive(t, activated)
		cleanup, err := m.RemoveDeferred("local")
		if err != nil {
			t.Fatal(err)
		}
		cleanupDone := make(chan error, 1)
		go func() { cleanupDone <- cleanup() }()
		receive(t, canceled)
		releaseActivationOnce()
		receive(t, cleanupStarted)
		requireManagerPending(t, cleanupDone, "remove cleanup")
		replacement := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
		if err := m.Register(t.Context(), replacement, true); !errors.Is(err, ErrConflict) {
			t.Fatalf("same-ID registration bypassed rollback tombstone: %v", err)
		}
		releaseCleanupOnce()
		if err := receive(t, cleanupDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, prepareDone); !errors.Is(err, ErrRetired) {
			t.Fatalf("reloading candidate after removal: %v", err)
		}
		if err := m.Register(t.Context(), replacement, true); err != nil {
			t.Fatalf("same-ID registration after rollback: %v", err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup counts after close: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
	})

	t.Run("aborting", func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		activated := make(chan struct{})
		cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
		releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
		defer releaseCleanupOnce()
		var activations, oldCleanups, candidateCleanups atomic.Int32
		d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(ctx context.Context, r *Run) error {
			switch activations.Add(1) {
			case 1:
				return r.Own(func() error { oldCleanups.Add(1); return nil })
			case 2:
				if err := r.Own(func() error {
					candidateCleanups.Add(1)
					close(cleanupStarted)
					<-releaseCleanup
					return nil
				}); err != nil {
					return err
				}
				close(activated)
				<-ctx.Done()
				return ctx.Err()
			default:
				return nil
			}
		}}
		register(t, m, d)
		old := state(t, m, "local", Active)
		prepareCtx, cancelPrepare := context.WithCancel(t.Context())
		defer cancelPrepare()
		prepareDone := make(chan error, 1)
		go func() {
			_, err := m.Prepare(prepareCtx, "local", old.Generation)
			prepareDone <- err
		}()
		receive(t, activated)
		cancelPrepare()
		receive(t, cleanupStarted)
		cleanup, err := m.RemoveDeferred("local")
		if err != nil {
			t.Fatal(err)
		}
		cleanupDone := make(chan error, 1)
		go func() { cleanupDone <- cleanup() }()
		requireManagerPending(t, cleanupDone, "remove cleanup")
		replacement := Definition{ID: "local", Version: "1", Source: Local, Activate: func(context.Context, *Run) error { return nil }}
		if err := m.Register(t.Context(), replacement, true); !errors.Is(err, ErrConflict) {
			t.Fatalf("same-ID registration bypassed rollback tombstone: %v", err)
		}
		releaseCleanupOnce()
		if err := receive(t, cleanupDone); err != nil {
			t.Fatal(err)
		}
		if err := receive(t, prepareDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("aborting candidate result: %v", err)
		}
		if err := m.Register(t.Context(), replacement, true); err != nil {
			t.Fatalf("same-ID registration after rollback: %v", err)
		}
		state(t, m, "local", Active)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
			t.Fatalf("cleanup counts after close: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
		}
	})
}

func TestDisableDrainsPreparedCandidateWithoutSelfWaitRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	cleanupStarted, releaseCleanup := make(chan struct{}), make(chan struct{})
	releaseCleanupOnce := sync.OnceFunc(func() { close(releaseCleanup) })
	defer releaseCleanupOnce()
	var activations, oldCleanups, candidateCleanups atomic.Int32
	d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(_ context.Context, r *Run) error {
		switch activations.Add(1) {
		case 1:
			return r.Own(func() error { oldCleanups.Add(1); return nil })
		case 2:
			return r.Own(func() error {
				candidateCleanups.Add(1)
				close(cleanupStarted)
				<-releaseCleanup
				return nil
			})
		default:
			return nil
		}
	}}
	register(t, m, d)
	old := state(t, m, "local", Active)
	candidate, err := m.Prepare(t.Context(), "local", old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("local") }()
	receive(t, cleanupStarted)
	requireManagerPending(t, disableDone, "disable")
	releaseCleanupOnce()
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatalf("prepared candidate committed after disable: %v", err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup counts: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup replayed: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
}

func TestDisableWaitsForPublishingCandidateRollbackRegression(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	publishingEntered, releasePublish := make(chan struct{}), make(chan struct{})
	releasePublishOnce := sync.OnceFunc(func() { close(releasePublish) })
	defer releasePublishOnce()
	var activations, oldCleanups, candidateCleanups atomic.Int32
	d := Definition{ID: "local", Version: "1", Source: Local, Activate: func(_ context.Context, r *Run) error {
		switch activations.Add(1) {
		case 1:
			return r.Own(func() error { oldCleanups.Add(1); return nil })
		case 2:
			if err := r.Own(func() error { candidateCleanups.Add(1); return nil }); err != nil {
				return err
			}
			return r.StagePrepared(func(context.Context, *Run) (func(), func(context.Context, *Run) error, error) {
				close(publishingEntered)
				<-releasePublish
				return func() {}, func(context.Context, *Run) error { return nil }, nil
			}, nil)
		default:
			return nil
		}
	}}
	register(t, m, d)
	old := state(t, m, "local", Active)
	candidate, err := m.Prepare(t.Context(), "local", old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan error, 1)
	go func() { commitDone <- candidate.Commit(t.Context()) }()
	receive(t, publishingEntered)
	disableDone := make(chan error, 1)
	go func() { disableDone <- m.Disable("local") }()
	requireManagerPending(t, disableDone, "disable")
	releasePublishOnce()
	if err := receive(t, disableDone); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, commitDone); !errors.Is(err, ErrRetired) {
		t.Fatalf("publishing candidate commit result: %v", err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup counts: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
	state(t, m, "local", Disabled)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if oldCleanups.Load() != 1 || candidateCleanups.Load() != 1 {
		t.Fatalf("cleanup replayed: old=%d candidate=%d", oldCleanups.Load(), candidateCleanups.Load())
	}
}
