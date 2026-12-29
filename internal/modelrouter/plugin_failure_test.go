package modelrouter

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/openai"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestModelServicePrivateErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "context_length_exceeded: synthetic-private-body", http.StatusBadRequest)
	}))
	defer server.Close()
	db := catalogTestDB(t, storage.SQLite)
	catalog := seedCatalog(t, db, server.URL)
	routes := NewSQL(db, "instance-a")
	cfg := routes.Draft()
	for _, workload := range []Workload{WorkloadDialogue, WorkloadEmbedding} {
		cfg.GlobalBindings[workload] = Binding{Mode: BindingModel, ModelID: "model-a"}
	}
	if err := routes.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Publish(); err != nil {
		t.Fatal(err)
	}
	_, client := registerModel(t, db, nil)
	ctx := t.Context()
	provider := client.Provider(WorkloadDialogue, time.Second)
	_, embed, err := client.EmbeddingSession(ctx, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		var upstream *openai.HTTPError
		var endpoint *url.Error
		if err == nil || strings.Contains(err.Error(), "synthetic-private") || strings.Contains(err.Error(), server.URL) || errors.As(err, &upstream) || errors.As(err, &endpoint) {
			t.Errorf("private provider error escaped (%T)", err)
		}
	}
	_, err = embed.Embed(ctx, core.EmbeddingRequest{Input: []string{"test"}})
	check(err)
	if status, ok := modelservice.HTTPStatus(err); !errors.Is(err, modelservice.ErrInputTooLong) || !ok || status != http.StatusBadRequest || modelservice.Retryable(err) {
		t.Error("input-length or HTTP classification lost")
	}
	// The privileged diagnostic retains the original error, unlike the public service.
	_, _, err = catalog.testModel(ctx, "model-a", "shared", ActiveConfigurationOwner)
	var diagnostic *openai.HTTPError
	if !errors.As(err, &diagnostic) || !strings.Contains(diagnostic.Body, "synthetic-private-body") {
		t.Error("administrator diagnostic lost its upstream response")
	}
	cfg = catalog.Draft()
	cfg.Endpoints[0].APIFormat = "custom"
	cfg.Endpoints[0].BaseURL = server.URL + "/exact?token=synthetic-private-query"
	if err := catalog.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	server.Close()
	_, err = provider.Chat(ctx, core.ChatRequest{})
	check(err)
	if !errors.Is(err, modelservice.ErrNetwork) || !modelservice.Retryable(err) {
		t.Error("connection refusal lost its retry classification")
	}
}

func secondModelReader(t *testing.T, graph *pluginlife.Manager) *modelservice.Client {
	t.Helper()
	var other *modelservice.Client
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: "second-reader", Version: "test", Source: pluginlife.Native,
		RequiresServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			other = modelservice.ForRun(run)
			return nil
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	return other
}

func awaitSQLWait(t *testing.T, pool *sql.DB, previous int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for pool.Stats().WaitCount == previous {
		if time.Now().After(deadline) {
			t.Fatal("request did not enter SQL")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestModelServicePinnedRequestsIndependentOfBlockedSnapshot(t *testing.T) {
	arrived := make(chan struct{}, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("request was not canceled")
		}
	}))
	defer server.Close()
	db := seedStreamingModel(t, server)
	graph, client := registerModel(t, db, nil)
	other := secondModelReader(t, graph)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pinned := client.WithSnapshot(ctx, client.Snapshot(ctx))
	_, embed, err := client.EmbeddingSession(pinned, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	provider := client.Provider(WorkloadDialogue, 5*time.Second)
	pool := db.SQL.(*sql.DB)
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waits := pool.Stats().WaitCount
	blocked := make(chan struct{})
	go func() { other.Snapshot(ctx); close(blocked) }()
	awaitSQLWait(t, pool, waits)
	// None of these calls needs a new snapshot or a paid-response write.
	done := make(chan error, 3)
	go func() { _, err := provider.Chat(pinned, core.ChatRequest{}); done <- err }()
	go func() {
		_, err := provider.Stream(pinned, core.ChatRequest{}, func(context.Context, string) error { return nil })
		done <- err
	}()
	go func() { _, err := embed.Embed(pinned, core.EmbeddingRequest{Input: []string{"test"}}); done <- err }()
	for range 3 {
		select {
		case <-arrived:
		case err := <-done:
			t.Fatalf("pinned call failed before reaching HTTP: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("pinned request blocked behind another consumer's SQL read")
		}
	}
	drained := make(chan error, 1)
	go func() { drained <- graph.Disable("reader") }()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumer disable blocked behind SQL")
	}
	for range 3 {
		select {
		case err := <-done:
			if !errors.Is(err, pluginlife.ErrRetired) {
				t.Errorf("pinned request: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("pinned call did not drain")
		}
	}
	select {
	case <-blocked:
		t.Fatal("disabling one consumer interrupted an unrelated SQL read")
	default:
	}
}

func TestModelServiceSnapshotDrainsBlockedSQL(t *testing.T) {
	for _, stop := range []string{"cancel", "disable"} {
		t.Run(stop, func(t *testing.T) {
			db := catalogTestDB(t, storage.SQLite)
			seedCatalog(t, db, "https://fixture.invalid/v1")
			bindInstance(t, NewSQL(db, "instance-a"), "model-a")
			graph, client := registerModel(t, db, nil)
			pool := db.SQL.(*sql.DB)
			conn, err := pool.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			waits := pool.Stats().WaitCount
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				snapshot := client.Snapshot(ctx)
				_, err := snapshot.Resolve(t.Context(), WorkloadDialogue, Scope{})
				result <- err
			}()
			awaitSQLWait(t, pool, waits)
			want := context.Canceled
			drained := make(chan error, 1)
			if stop == "disable" {
				want = pluginlife.ErrRetired
				go func() { drained <- graph.Disable(PluginID) }()
			} else {
				cancel()
				drained <- nil
			}
			for name, ch := range map[string]<-chan error{"snapshot": result, "disable": drained} {
				select {
				case err := <-ch:
					if name == "snapshot" && !errors.Is(err, want) || name == "disable" && err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("%s blocked on SQL after %s", name, stop)
				}
			}
			if n := pool.Stats().WaitCount - waits; n != 1 {
				t.Fatalf("cancellation attempted more SQL or fallback: %d waits", n)
			}
		})
	}
}
