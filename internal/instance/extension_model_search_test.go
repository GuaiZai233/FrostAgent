//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestModelExtensionSearchContext(t *testing.T) {
	checkModelSearchContext(t, testManager(t))
}

func TestPostgresModelExtensionSearchContext(t *testing.T) {
	checkModelSearchContext(t, postgresRestoreManager(t))
}

func TestModelExtensionSearchBlockedWriter(t *testing.T) {
	m := testManager(t)
	rt := modelHTTPRuntime(t, m, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/embeddings" {
			fmt.Fprint(w, `{"data":[{"embedding":[0,1]}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"live"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	})
	scope := runtimescope.New(nil, nil, nil)
	t.Cleanup(func() { scope.Cancel(); scope.Wait() })
	store := memory.NewSQLStore(m.db, rt.Engine.InstanceID)
	groups := memory.NewSQLGroupManager(m.db, rt.Engine.InstanceID, scope)
	models := rt.Engine.Models
	indexes, err := memory.NewEmbeddings(scope, store, groups, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := memory.SearchScope{Type: memory.ScopePrivate, Owner: "fixture-owner"}
	group := memory.SearchScope{Type: memory.ScopeGroup, Platform: "fixture", GroupID: "fixture-group"}
	g, err := groups.GetGroupStoreForPlatform(group.Platform, group.GroupID)
	if err != nil {
		t.Fatal(err)
	}

	// Hold the only SQL connection. Both validators run under their respective
	// write locks, before the writers try to use the connection.
	guard, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	tx, err := m.db.SQL.BeginTx(guard, nil)
	if err != nil {
		t.Fatal(err)
	}
	locked, written := make(chan struct{}, 2), make(chan error, 2)
	validate := func() bool { locked <- struct{}{}; return true }
	go func() {
		written <- store.SaveConditionally(memory.MemoryEntry{ID: "note", Owner: owner.Owner, Content: "note", Source: memory.SourceManual}, validate)
	}()
	go func() {
		written <- g.SaveGroupEntriesConditionallyContext(t.Context(), []memory.MemoryEntry{{ID: "group-note", Content: "note", Source: memory.SourceManual}}, validate)
	}()
	resume := sync.OnceFunc(func() {
		_ = tx.Rollback()
		for range 2 {
			if err := <-written; err != nil {
				t.Error(err)
			}
		}
	})
	defer resume()
	for range 2 {
		select {
		case <-locked:
		case <-guard.Done():
			t.Fatal("writers did not acquire both locks")
		}
	}

	// All-private search needs the store before it can resolve a model. The
	// callback must drain on the VM deadline, not when the SQL writer finishes.
	var lookupErr error
	out, err := models.Provider(modelservice.WorkloadDialogue, 8*time.Second).Stream(t.Context(), core.ChatRequest{}, func(live context.Context, _ string) error {
		_, lookupErr = indexes.Search(live, memory.SearchScope{Type: memory.ScopePrivate}, "note", 1)
		return lookupErr
	})
	if err == nil || out != nil || !errors.Is(lookupErr, context.DeadlineExceeded) || guard.Err() != nil {
		t.Fatalf("stream=%v search=%v guard=%v", err, lookupErr, guard.Err())
	}
	probe, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := models.Snapshot(probe).Resolve(probe, modelservice.WorkloadDialogue, modelservice.Scope{}); err != nil || guard.Err() != nil || len(written) != 0 {
		t.Fatalf("VM did not recover before writers resumed: %v", err)
	}
	for _, s := range []memory.SearchScope{owner, group} {
		lookup, stop := context.WithTimeout(t.Context(), 150*time.Millisecond)
		_, err := indexes.Search(lookup, s, "note", 1)
		stop()
		if !errors.Is(err, context.DeadlineExceeded) || guard.Err() != nil {
			t.Fatalf("search %+v waited for a writer: %v (guard=%v)", s, err, guard.Err())
		}
	}
	resume()
	for _, s := range []memory.SearchScope{owner, group} {
		indexes.Update(s)
		indexes.Wait()
		hits, err := indexes.Search(t.Context(), s, "note", 1)
		if err != nil || len(hits) != 1 {
			t.Fatalf("search %+v after writer committed: hits=%d err=%v", s, len(hits), err)
		}
	}
}

func checkModelSearchContext(t *testing.T, m *Manager) {
	t.Helper()
	busy, release, streamed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	rt := modelHTTPRuntime(t, m, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch {
		case r.URL.Path == "/v1/embeddings":
			fmt.Fprint(w, `{"data":[{"embedding":[0,1]}]}`)
		case req.Stream:
			// A CR-only event must reach the callback without another byte.
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"live"},"finish_reason":"stop"}]}`+"\r\r")
			w.(http.Flusher).Flush()
			select {
			case <-streamed:
				fmt.Fprint(w, "data: [DONE]\r\r")
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("callback did not return")
			}
		default:
			close(busy)
			select {
			case <-release:
				fmt.Fprint(w, `{"choices":[{"message":{"content":"done"}}]}`)
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("VM was not released")
			}
		}
	})
	scope := runtimescope.New(nil, nil, nil)
	t.Cleanup(func() { scope.Cancel(); scope.Wait() })
	store := memory.NewSQLStore(m.db, rt.Engine.InstanceID)
	groups := memory.NewSQLGroupManager(m.db, rt.Engine.InstanceID, scope)
	indexes, err := memory.NewEmbeddings(scope, store, groups, rt.Engine.Models, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := memory.SearchScope{Type: memory.ScopePrivate, Owner: "fixture-owner"}
	if err := store.Save(memory.MemoryEntry{ID: "fixture-note", Owner: owner.Owner, Content: "note", Source: memory.SourceManual}); err != nil {
		t.Fatal(err)
	}
	group := memory.SearchScope{Type: memory.ScopeGroup, Platform: "fixture", GroupID: "fixture-group"}
	groupStore, err := groups.GetGroupStoreForPlatform(group.Platform, group.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if err := groupStore.Save(memory.MemoryEntry{ID: "group-note", Content: "note", Source: memory.SourceManual}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, s := range []memory.SearchScope{owner, group} {
		if _, err := indexes.Search(ctx, s, "note", 1); !errors.Is(err, memory.ErrEmbeddingNotReady) {
			t.Fatalf("initial search: %v", err)
		}
		// Shared rebuilds must outlive the initiating search request.
		indexes.Wait()
	}
	scopes := []memory.SearchScope{owner, {Type: memory.ScopePrivate}, group}
	checkReady := func() {
		t.Helper()
		for _, s := range scopes {
			lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
			hits, err := indexes.Search(lookup, s, "note", 1)
			cancel()
			want := "fixture-note"
			if s.Type == memory.ScopeGroup {
				want = "group-note"
			}
			if err != nil || len(hits) != 1 || hits[0].ID != want {
				t.Fatalf("search %+v: hits=%v err=%v", s, hits, err)
			}
		}
	}
	checkReady()
	p := rt.Engine.Models.Provider(modelservice.WorkloadDialogue, 1500*time.Millisecond)
	chat := make(chan error, 1)
	go func() {
		_, err := p.Chat(ctx, core.ChatRequest{})
		chat <- err
	}()
	select {
	case <-busy:
	case <-time.After(2 * time.Second):
		t.Fatal("chat never acquired VM")
	}
	for _, s := range scopes {
		lookup, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		_, err := indexes.Search(lookup, s, "note", 1)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("busy search %+v: %v", s, err)
		}
	}
	close(release)
	if err := <-chat; err != nil {
		t.Fatalf("search waited for the busy VM or interrupted chat: %v", err)
	}
	checkReady()

	// A lost call-path marker would wait for this very callback to release
	// the VM. Bound even that failure by canceling the separate index scope.
	watchdog := time.AfterFunc(2*time.Second, scope.Cancel)
	defer watchdog.Stop()
	out, err := p.Stream(ctx, core.ChatRequest{}, func(live context.Context, text string) error {
		defer close(streamed)
		for _, s := range scopes {
			if _, err := indexes.Search(live, s, "note", 1); !errors.Is(err, modelservice.ErrFailed) || live.Err() != nil {
				return fmt.Errorf("recursive search %+v: %v (callback: %v)", s, err, live.Err())
			}
		}
		return nil
	})
	if !watchdog.Stop() || err != nil || out == nil || out.Message.Content != "live" {
		t.Fatalf("stream callback blocked or failed: %v", err)
	}
	checkReady()
}
