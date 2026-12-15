package sticker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func allowCollection(fn func() error) error { return fn() }

func waitForCollection(t *testing.T, s *Stealer) {
	t.Helper()
	// ObserveScoped acquires capacity before returning, so filling all slots
	// waits for all admitted workers, including workers which elected to skip.
	for range cap(s.sem) {
		select {
		case s.sem <- struct{}{}:
		case <-time.After(3 * time.Second):
			t.Fatal("collection worker failed to exit")
		}
	}
	for range cap(s.sem) {
		<-s.sem
	}
}

func TestCollectionPolicyScopeDecisionAndRollback(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worker := NewInactiveSummarizer(store, nil, nil)
	s := NewStealer(store, worker)
	s.random = func() float64 { t.Error("plugin fell through to Go sampling"); return 0 }
	var decisions, loaded atomic.Int32
	data := []byte("GIF89a automatic")
	id := HashBytes(data)
	loader := func(context.Context) ([]byte, error) { loaded.Add(1); return data, nil }
	p := &CollectionPolicy{Commit: allowCollection, Auto: func(_ context.Context, session string) (CollectionDecision, error) {
		if session != "group:test" {
			t.Errorf("unexpected session: %s", session)
		}
		return CollectionDecision{Collect: decisions.Add(1) > 1, Summarize: true}, nil
	}}
	s.SetPolicy(p)
	s.ObserveScoped("group:test", "skipped", 0, "conn", loader, true)
	waitForCollection(t, s)
	if loaded.Load() != 0 {
		t.Fatal("sample miss loaded image")
	}
	for _, msg := range []string{"a", "a", "b"} {
		s.ObserveScoped("group:test", msg, 0, "conn", loader, true)
	}
	waitForCollection(t, s)
	entry, ok := store.Get(id)
	if !ok || entry.Weight != 1 || loaded.Load() != 2 || len(worker.queue) != 1 {
		t.Fatalf("entry=%+v loads=%d queue=%d", entry, loaded.Load(), len(worker.queue))
	}
	manual := func(session, conn string, commit func(func() error) error) error {
		_, _, err := s.CollectObservedScoped(t.Context(), session, "b", 0, conn, func(ctx context.Context, msg string, index int) ([]byte, error) {
			return loader(ctx)
		}, p, CollectionDecision{Collect: true, IncrementWeight: true}, commit)
		return err
	}
	for _, bad := range [][2]string{{"group:other", "conn"}, {"group:test", "other"}, {"group:test", ""}} {
		if err := manual(bad[0], bad[1], allowCollection); !errors.Is(err, ErrStickerNotInScope) {
			t.Fatal(err)
		}
	}
	if loaded.Load() != 2 {
		t.Fatal("cross-scope image read")
	}
	if err := manual("group:test", "conn", func(func() error) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := manual("group:test", "conn", allowCollection); err != nil {
		t.Fatal(err)
	}
	if entry, _ := store.Get(id); entry.Weight != 2 {
		t.Fatal(entry)
	}
	s.SetPolicy(&CollectionPolicy{})
	s.ObserveScoped("group:test", "disabled", 0, "conn", loader, true)
	if len(worker.queue) != 0 || worker.EnqueueUnsummarized() != 0 {
		t.Fatal("retired summaries admitted")
	}
	if _, err := s.Steal(t.Context(), data); !errors.Is(err, ErrStickerNotInScope) {
		t.Fatal(err)
	}
	s.SetPolicy(nil)
	if err := manual("group:test", "conn", allowCollection); !errors.Is(err, ErrStickerNotInScope) {
		t.Fatal(err)
	}
	if _, _, err := s.StealObservedScoped(t.Context(), "group:test", "", 0, "conn", nil); !errors.Is(err, ErrStickerNotInScope) {
		t.Fatal("rollback inherited stale observations")
	}
	if result, err := s.Steal(t.Context(), data); err != nil || !result.Duplicate {
		t.Fatal(result, err)
	}
}

func TestCollectionPolicyAdmissionOrder(t *testing.T) {
	s := NewStealer(nil, nil)
	for range cap(s.sem) {
		s.sem <- struct{}{}
	}
	decisions := 0
	p := &CollectionPolicy{Commit: allowCollection, Auto: func(context.Context, string) (CollectionDecision, error) {
		decisions++
		return CollectionDecision{Collect: true}, nil
	}}
	s.SetPolicy(p)
	s.ObserveScoped("group:test", "message", 0, "connection", func(context.Context) ([]byte, error) {
		t.Error("automatic loader ran at capacity")
		return nil, nil
	}, true)
	if decisions != 1 {
		t.Fatal("must sample before checking automatic capacity")
	}
	loaded := false
	_, _, err := s.CollectObservedScoped(t.Context(), "group:test", "message", 0, "connection",
		func(context.Context, string, int) ([]byte, error) {
			loaded = true
			return []byte("GIF89a test"), nil
		}, p, CollectionDecision{Collect: true}, allowCollection)
	if !loaded || !errors.Is(err, ErrStealerBusy) {
		t.Fatalf("explicit load must precede busy check: loaded=%t err=%v", loaded, err)
	}
}

func TestCollectionPolicyRetiresPendingLoads(t *testing.T) {
	for _, transition := range []string{"disconnect", "replace", "Go rollback", "Go retirement"} {
		t.Run(transition, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := NewStealer(store, nil)
			s.random = func() float64 { return 0 }
			p := &CollectionPolicy{Commit: allowCollection, Auto: func(context.Context, string) (CollectionDecision, error) {
				return CollectionDecision{Collect: true}, nil
			}}
			if transition != "Go retirement" {
				s.SetPolicy(p)
			}
			started, release := make(chan struct{}), make(chan struct{})
			s.ObserveScoped("group:test", "message", 0, "conn", func(context.Context) ([]byte, error) {
				close(started)
				<-release
				return []byte("GIF89a stale"), nil
			}, true)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("image load not started")
			}
			switch transition {
			case "disconnect":
				s.ClearObservedScope("conn")
			case "Go rollback":
				s.SetPolicy(nil)
			default:
				s.SetPolicy(p)
			}
			close(release)
			waitForCollection(t, s)
			if len(store.List()) != 0 {
				t.Fatal("stale collection committed")
			}
		})
	}
}

func TestCollectionGenerationDoesNotReplaySummary(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a generation fixture")
	id := HashBytes(data)
	if err := store.Add(id, id+".gif", data); err != nil {
		t.Fatal(err)
	}
	vision := &blockingStickerVision{started: make(chan struct{}), release: make(chan struct{})}
	worker := NewInactiveSummarizer(store, vision, nil)
	s := NewStealer(store, worker)
	old, next := &CollectionPolicy{Commit: allowCollection, ResumeSummaries: true}, &CollectionPolicy{Commit: allowCollection, ResumeSummaries: true}
	s.SetPolicy(old)
	gen := s.gate.snapshot()
	worker.Start()
	defer worker.Stop()
	defer s.SetPolicy(&CollectionPolicy{})
	defer close(vision.release)
	worker.Enqueue(id)
	select {
	case <-vision.started:
	case <-time.After(3 * time.Second):
		t.Fatal("vision call never started")
	}
	worker.Enqueue(id)
	if err := s.PublishPolicy(old, next, func() error { return context.Canceled }); err == nil || !gen.active() || len(worker.queue) != 1 {
		t.Fatal("failed publication canceled or discarded old work")
	}
	if err := s.PublishPolicy(old, next, func() error { return nil }); err != nil || gen.active() || len(worker.queue) != 0 || s.gate.snapshot().policy != next {
		t.Fatal("replacement retained or replayed old summary work", err)
	}
	if err := s.PublishPolicy(old, next, func() error { t.Error("stale generation published"); return nil }); err == nil {
		t.Fatal("accepted stale collection owner")
	}
}

type blockingStickerVision struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (v *blockingStickerVision) DescribeContext(ctx context.Context, _, _ string) (string, []string, bool, error) {
	v.once.Do(func() { close(v.started) })
	<-ctx.Done()
	if v.release != nil {
		<-v.release
	}
	return "late result", nil, false, nil
}

func TestCollectionPolicyCancelsVisionAndResumesAfterEnable(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("GIF89a pending summary")
	id := HashBytes(data)
	if err := store.Add(id, id+".gif", data); err != nil {
		t.Fatal(err)
	}
	vision := &blockingStickerVision{started: make(chan struct{})}
	worker := NewInactiveSummarizer(store, vision, nil)
	s := NewStealer(store, worker)
	s.SetPolicy(&CollectionPolicy{Commit: allowCollection, ResumeSummaries: true})
	if len(worker.queue) != 0 {
		t.Fatal("pre-publication queue")
	}
	s.SetPolicy(&CollectionPolicy{})
	worker.Start()
	defer worker.Stop()
	defer s.SetPolicy(&CollectionPolicy{})
	if worker.EnqueueUnsummarized() != 0 {
		t.Fatal("disabled retry admitted")
	}
	s.SetPolicy(&CollectionPolicy{Commit: allowCollection, ResumeSummaries: true})
	select {
	case <-vision.started:
	case <-time.After(3 * time.Second):
		t.Fatal("did not resume summaries")
	}
	s.SetPolicy(&CollectionPolicy{})
	worker.Stop()
	if entry, _ := store.Get(id); entry.Status != StatusUnsummarized || entry.Description != "" {
		t.Fatal(entry)
	}
}
