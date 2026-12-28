package modelrouter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func completeStream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func TestModelServiceDeadlineIncludesSnapshot(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			testModelSnapshotDeadline(t, stream)
		})
	}
}

func testModelSnapshotDeadline(t *testing.T, stream bool) {
	server, calls := completeStream(t)
	db := seedStreamingModel(t, server)
	_, client := registerModel(t, db, nil)
	pool := db.SQL.(*sql.DB)
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waits := pool.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		provider := client.Provider(WorkloadDialogue, 250*time.Millisecond)
		var out *core.ChatResponse
		var err error
		if stream {
			out, err = provider.Stream(t.Context(), core.ChatRequest{}, func(context.Context, string) error {
				t.Error("delivered delta after snapshot timeout")
				return nil
			})
		} else {
			out, err = provider.Chat(t.Context(), core.ChatRequest{})
		}
		if out != nil {
			t.Error("returned terminal response after snapshot timeout")
		}
		done <- err
	}()
	awaitSQLWait(t, pool, waits)
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Error("stream deadline did not cancel snapshot read")
		conn.Close()
		err = <-done
	}
	if !errors.Is(err, context.DeadlineExceeded) || t.Context().Err() != nil || calls.Load() != 0 || pool.Stats().WaitCount != waits+1 {
		t.Fatalf("stream: %v; parent: %v; HTTP requests: %d; SQL waits: %d", err, t.Context().Err(), calls.Load(), pool.Stats().WaitCount-waits)
	}
}

func TestModelServicePaidUsageDrainsBlockedStore(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("storage-recovers=%t", release), func(t *testing.T) {
			server, calls := completeStream(t)
			db := seedStreamingModel(t, server)
			store, err := tokenusage.New(db, "instance-a", "")
			if err != nil {
				t.Fatal(err)
			}
			graph, client := registerModel(t, db, store)
			ctx := client.WithSnapshot(t.Context(), client.Snapshot(t.Context()))
			pool := db.SQL.(*sql.DB)
			conn, err := pool.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			waits := pool.Stats().WaitCount
			read := make(chan error, 1)
			go func() { _, err := store.Snapshot(ctx); read <- err }()
			awaitSQLWait(t, pool, waits)
			// The reader now owns the accounting lock while waiting for SQL.
			seen := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				out, err := client.Provider(WorkloadDialogue, 0).Stream(ctx, core.ChatRequest{}, func(context.Context, string) error {
					close(seen)
					return nil
				})
				if out != nil {
					t.Error("delivered retired result")
				}
				done <- err
			}()
			select {
			case <-seen:
			case <-time.After(3 * time.Second):
				t.Fatal("no stream response")
			}
			select {
			case err := <-done:
				t.Fatalf("skipped accounting: %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			drained := make(chan error, 1)
			go func() { drained <- graph.Disable("reader") }()
			select {
			case err := <-drained:
				t.Fatalf("did not drain paid usage: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if release {
				conn.Close()
			}
			select {
			case err := <-drained:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(7 * time.Second):
				t.Fatal("usage or failure marker still blocked by an unrelated SQL read")
			}
			if err := <-done; !errors.Is(err, pluginlife.ErrRetired) {
				t.Fatalf("retired stream: %v", err)
			}
			conn.Close()
			if err := <-read; err != nil {
				t.Fatal(err)
			}
			snap, err := store.Snapshot(ctx)
			var count int64
			for _, row := range snap.Modules {
				count += row.Requests
			}
			if err != nil || calls.Load() != 1 || snap.Incomplete == release || release && count != 1 || !release && count != 0 {
				t.Fatalf("paid response: calls=%d recorded=%d incomplete=%v err=%v", calls.Load(), count, snap.Incomplete, err)
			}
		})
	}
}

type badModelInput struct{}

func (badModelInput) MarshalJSON() ([]byte, error) { panic("private consumer panic") }

func TestModelServiceRejectsExecutableInputWithoutRetiringProvider(t *testing.T) {
	server, calls := completeStream(t)
	graph, client := registerModel(t, seedStreamingModel(t, server), nil)
	other := secondModelReader(t, graph)
	provider := client.Provider(WorkloadDialogue, time.Second)
	bad := core.ChatRequest{Tools: []core.Tool{{Name: "bad", Parameters: map[string]any{"default": []any{badModelInput{}}}}}}
	if out, err := provider.Chat(t.Context(), bad); out != nil || !errors.Is(err, pluginlife.ErrOperation) {
		t.Errorf("tool schema error escaped: result=%v err=%v", out != nil, err)
	}
	bad = core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: badModelInput{}}}}
	if out, err := provider.Stream(t.Context(), bad, func(context.Context, string) error { return nil }); out != nil || !errors.Is(err, pluginlife.ErrOperation) {
		t.Errorf("content error escaped: result=%v err=%v", out != nil, err)
	}
	if calls.Load() != 0 {
		t.Error("sent invalid input")
	}
	good := core.ChatRequest{Tools: []core.Tool{{Name: "good", Parameters: map[string]any{"required": []string{"query"}}}}}
	out, err := other.Provider(WorkloadDialogue, time.Second).Chat(t.Context(), good)
	if err != nil || out == nil || out.Message.Content != "done" || calls.Load() != 1 {
		t.Fatalf("shared provider unavailable to sibling: calls=%d err=%v", calls.Load(), err)
	}
}
