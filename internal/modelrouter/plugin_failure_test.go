package modelrouter

import (
	"context"
	"database/sql"
	"errors"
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
	_, _, err = catalog.TestActiveModel(ctx, "model-a", "shared")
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
			deadline := time.Now().Add(3 * time.Second)
			for pool.Stats().WaitCount == waits {
				if time.Now().After(deadline) {
					t.Fatal("snapshot did not enter SQL")
				}
				time.Sleep(time.Millisecond)
			}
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
