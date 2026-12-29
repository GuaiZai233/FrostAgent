package memory

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestEmbeddingRebuildRecoversAfterModelRetirement(t *testing.T) {
	for _, phase := range []string{"reflection", "summary", "embedding"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			started, retired, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			defer close(release)
			old := &rebuildModelSession{summary: "old summary", pause: func(ctx context.Context, operation string) {
				if operation == phase {
					close(started)
					<-ctx.Done()
					close(retired)
					<-release
				}
			}}
			newModel := &rebuildModelSession{summary: "new summary"}
			lifecycle := pluginlife.New(ctx, nil)
			t.Cleanup(func() {
				if err := lifecycle.Close(); err != nil {
					t.Error(err)
				}
			})
			provider := pluginlife.Definition{
				ID: "synthetic-model-provider", Version: "test", Source: pluginlife.Native,
				ProvidesServices: []string{modelservice.Name},
				Activate: func(_ context.Context, run *pluginlife.Run) error {
					model := newModel
					if _, exists := lifecycle.ServiceStatus(modelservice.Name); !exists {
						model = old
					}
					return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
				},
			}
			var models *modelservice.Client
			consumer := pluginlife.Definition{
				ID: "synthetic-memory-consumer", Version: "test", Source: pluginlife.Native,
				OptionalServices: []string{modelservice.Name},
				Activate: func(_ context.Context, run *pluginlife.Run) error {
					models = modelservice.ForRun(run)
					return nil
				},
			}
			for _, def := range []pluginlife.Definition{provider, consumer} {
				if err := lifecycle.Register(ctx, def, true); err != nil {
					t.Fatal(err)
				}
			}

			root := t.TempDir()
			scope := runtimescope.New(nil, nil, nil)
			t.Cleanup(func() { scope.Cancel(); scope.Wait() })
			store := NewStore(filepath.Join(root, "brain.json"))
			reflector := NewReflector(store, NewCatalogStore(filepath.Join(root, "catalog.json")),
				models.Provider(modelservice.WorkloadReflection, time.Second), "synthetic-model", DefaultConfig())
			reflector.Scope = scope
			manager, err := NewEmbeddings(scope, store, NewGroupManager(root, scope), models, reflector)
			if err != nil {
				t.Fatal(err)
			}
			s := SearchScope{Type: ScopePrivate, Owner: "synthetic-owner"}
			if err := store.Save(MemoryEntry{
				ID: "synthetic-memory", Owner: s.Owner, Content: "warm tea", Source: SourceManual, SummaryNeedsRefresh: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.ensure(s); !errors.Is(err, ErrEmbeddingNotReady) {
				t.Fatalf("start rebuild: %v", err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("old model call did not start")
			}

			status, _ := lifecycle.ServiceStatus(modelservice.Name)
			candidate, err := lifecycle.Prepare(ctx, provider.ID, status.Generation)
			if err != nil {
				t.Fatal(err)
			}
			committed := make(chan error, 1)
			go func() { committed <- candidate.Commit(ctx) }()
			select {
			case <-retired:
			case <-time.After(3 * time.Second):
				t.Fatal("old model call did not retire")
			}
			// The replacement is published while the old call is draining.
			if _, err := models.Snapshot(ctx).Resolve(ctx, modelservice.WorkloadEmbedding, modelservice.Scope{}); err != nil {
				t.Fatalf("replacement service is unavailable: %v", err)
			}
			select {
			case release <- struct{}{}:
			case <-time.After(3 * time.Second):
				t.Fatal("old call did not drain")
			}
			if err := <-committed; err != nil {
				t.Fatal(err)
			}
			manager.Wait()
			state := manager.states[s]
			if state.Ready || !errors.Is(state.LastError, pluginlife.ErrRetired) {
				t.Fatalf("retired rebuild published or lost its failure: %+v", state)
			}
			if newModel.reflections != 0 || newModel.summaries != 0 || newModel.embeddings != 0 {
				t.Fatal("replacement model continued the retired batch")
			}
			wantSummary := "new summary"
			if phase == "embedding" {
				wantSummary = "old summary"
			} else {
				entries, err := store.ListByOwner(s.Owner)
				if err != nil || len(entries) != 1 || !entries[0].SummaryNeedsRefresh {
					t.Fatalf("retirement cleared the pending summary: %v %v", entries, err)
				}
			}

			manager.scan()
			manager.Wait()
			entries, err := manager.Search(ctx, s, "tea", 20)
			if err != nil || len(entries) != 1 || entries[0].Summary != wantSummary || entries[0].SummaryNeedsRefresh {
				t.Fatalf("same-revision replacement did not recover the index: %v %v", entries, err)
			}
			wantReflections := 0
			if phase == "reflection" {
				wantReflections = 1
			}
			if newModel.reflections != wantReflections {
				t.Fatalf("completed reflection was repeated or interrupted reflection was lost: got %d, want %d", newModel.reflections, wantReflections)
			}
		})
	}
}

func TestEmbeddingRebuildRecoversAfterPermanentProviderFailure(t *testing.T) {
	ctx := t.Context()
	life := pluginlife.New(ctx, nil)
	defer life.Close()
	var models modelservice.Client
	if err := life.Register(ctx, modelservice.LegacyConsumer("test", &models), true); err != nil {
		t.Fatal(err)
	}
	install := func(id string, model *rebuildModelSession) {
		t.Helper()
		if err := life.Register(ctx, pluginlife.Definition{
			ID: id, Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
			Activate: func(_ context.Context, run *pluginlife.Run) error {
				return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
			},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	old := &rebuildModelSession{failure: modelservice.HTTPError{StatusCode: 401}}
	install("old", old)
	root := t.TempDir()
	scope := runtimescope.New(nil, nil, nil)
	defer func() { scope.Cancel(); scope.Wait() }()
	store := NewStore(filepath.Join(root, "brain.json"))
	s := SearchScope{Type: ScopePrivate, Owner: "synthetic-owner"}
	if err := store.Save(MemoryEntry{ID: "sample", Owner: s.Owner, Content: "tea", Source: SourceManual}); err != nil {
		t.Fatal(err)
	}
	indexes, err := NewEmbeddings(scope, store, NewGroupManager(root, scope), &models, nil)
	if err != nil {
		t.Fatal(err)
	}
	scan := func() { indexes.scan(); indexes.Wait() }
	scan()
	scan()
	if status, _ := modelservice.HTTPStatus(indexes.states[s].LastError); status != 401 || old.embeddings != 1 {
		t.Fatalf("unexpected retry of credential failure: status=%d attempts=%d", status, old.embeddings)
	}
	if err := life.Disable("old"); err != nil {
		t.Fatal(err)
	}
	current := &rebuildModelSession{}
	install("replacement", current)
	scan()
	if !indexes.states[s].Ready || current.embeddings != 1 {
		t.Fatalf("replacement failed to wake index: %+v", indexes.states[s])
	}
	if err := life.Disable("replacement"); err != nil {
		t.Fatal(err)
	}
	reused := &rebuildModelSession{}
	install("same-space", reused)
	scan()
	if !indexes.states[s].Ready || reused.embeddings != 0 {
		t.Fatal("generation alone invalidated a compatible, completed index")
	}
}

type rebuildModelSession struct {
	summary                            string
	failure                            error
	pause                              func(context.Context, string)
	reflections, summaries, embeddings int
}

func (*rebuildModelSession) CatalogRevision() int64 { return 1 }

func (*rebuildModelSession) Resolve(context.Context, modelservice.Workload, modelservice.Scope) (modelservice.Target, error) {
	return modelservice.Target{UpstreamModel: "synthetic-model", EmbeddingFingerprint: "synthetic-vector-space"}, nil
}

func (m *rebuildModelSession) Chat(ctx context.Context, workload modelservice.Workload, req core.ChatRequest, _ time.Duration, _ func(context.Context, string) error) (*core.ChatResponse, error) {
	if workload != modelservice.WorkloadReflection {
		return nil, errors.New("unexpected workload for rebuild chat")
	}
	phase, text := "reflection", `{"topics":[],"outdated_ids":[],"merges":[]}`
	if req.MaxTokens == 512 {
		phase, text = "summary", m.summary
		m.summaries++
	} else {
		m.reflections++
	}
	if m.pause != nil {
		m.pause(ctx, phase)
	}
	return &core.ChatResponse{Message: core.ChatMessage{Content: text}}, nil
}

func (m *rebuildModelSession) Embed(ctx context.Context, _ core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	m.embeddings++
	if m.failure != nil {
		return nil, m.failure
	}
	if m.pause != nil {
		m.pause(ctx, "embedding")
	}
	return &core.EmbeddingResponse{Vectors: [][]float32{{1, 0}}}, nil
}
