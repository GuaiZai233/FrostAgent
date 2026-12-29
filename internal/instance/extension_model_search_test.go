//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
