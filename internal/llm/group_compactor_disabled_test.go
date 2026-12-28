package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestGroupCompactor_DisabledRouteStopsRetryAndResumes(t *testing.T) {
	for _, mode := range []string{"global", "group override"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"updated summary"}}]}`)
			}))
			defer server.Close()

			route := modelservice.Scope{Platform: "onebot", GroupID: "synthetic_disabled_group"}
			owner := "group:" + route.GroupID
			enabled := modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "global"}
			disabled := modelrouter.Binding{Mode: modelrouter.BindingDisabled}
			router := newRoutedRouter(t, func(cfg *modelrouter.Configuration) {
				cfg.Endpoints[0].BaseURL = server.URL
				cfg.GlobalBindings[modelrouter.WorkloadGroupCompact] = enabled
				if mode == "global" {
					cfg.GlobalBindings[modelrouter.WorkloadGroupCompact] = disabled
				} else {
					cfg.GroupOverrides = []modelrouter.GroupOverride{{
						Platform: "qq",
						GroupID:  route.GroupID,
						Bindings: map[modelrouter.Workload]modelrouter.Binding{modelrouter.WorkloadGroupCompact: disabled},
					}}
				}
			})
			logger := logs.New("", "Test", 20)
			models := modeltest.Client(t, router)
			compactor := NewGroupCompactor(models.Provider(modelservice.WorkloadGroupCompact, 2*time.Second), nil, "routed-compact", 1, time.Nanosecond)
			compactor.Scope = runtimescope.New(nil, nil, logger)
			compactor.SetRetryDelay(time.Hour)
			defer compactor.Close()

			session := &SessionContext{ConversationID: owner}
			session.SetGroupRunningSummary("previous summary")
			session.AppendGroupCompactMessage("buffered message", compactor.MaxBufferSize())
			compactor.TriggerWithScope(session, owner, route)
			compactor.Wait()

			compactor.mu.Lock()
			retry := compactor.scheduled[session.ConversationID] != nil
			compactor.mu.Unlock()
			if retry {
				t.Error("disabled route scheduled an automatic retry")
			}
			if entries := logger.Snapshot(); len(entries) != 0 {
				t.Errorf("disabled route emitted logs: %+v", entries)
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("disabled route sent %d upstream requests, want 0", got)
			}
			snapshot, ready := session.SnapshotGroupCompact(1)
			if !ready || snapshot.Summary != "previous summary" || len(snapshot.Messages) != 1 || snapshot.Messages[0].Content != "buffered message" {
				t.Fatalf("disabled route changed buffered context: %+v", snapshot)
			}

			cfg := router.Draft()
			cfg.GlobalBindings[modelrouter.WorkloadGroupCompact] = enabled
			cfg.GroupOverrides = nil
			if err := router.SaveDraft(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := router.Publish(); err != nil {
				t.Fatal(err)
			}
			// The next ordinary trigger can process the same batch without replacing the compactor.
			compactor.TriggerWithScope(session, owner, route)
			compactor.Wait()
			if calls, summary, buffered := requests.Load(), session.GroupRunningSummary(), session.GroupCompactBufferCount(); calls != 1 || summary != "updated summary" || buffered != 0 {
				t.Fatalf("compaction did not resume: calls=%d summary=%q buffered=%d, logs=%+v", calls, summary, buffered, logger.Snapshot())
			}
		})
	}
}

func TestGroupCompactor_ForcedRouteErrorPreservesCallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{name: "wrapped disabled", err: fmt.Errorf("compact route: %w", modelservice.ErrDisabled)},
		{name: "retired generation", err: pluginlife.ErrRetired},
		{name: "ordinary error with same text", err: errors.New(modelservice.ErrDisabled.Error()), wantRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &mockCompactorLLM{customReply: func(core.ChatRequest) (string, error) { return "", tc.err }}
			logger := logs.New("", "Test", 20)
			compactor := NewGroupCompactor(provider, nil, "test-model", 1, time.Hour)
			compactor.Scope = runtimescope.New(nil, nil, logger)
			defer compactor.Close()

			owner := "group:synthetic_disabled_group"
			session := &SessionContext{ConversationID: owner}
			session.AppendGroupCompactMessage("buffered message", compactor.MaxBufferSize())
			completed := make(chan error, 1)
			if err := compactor.ForceCompact(session, owner, modelservice.Scope{}, func(err error) { completed <- err }); err != nil {
				t.Fatalf("force compact: %v", err)
			}
			compactor.Wait()
			select {
			case err := <-completed:
				if err != tc.err {
					t.Errorf("callback error = %v, want original error %v", err, tc.err)
				}
			default:
				t.Error("force compact did not notify its completion callback")
			}
			compactor.mu.Lock()
			retry := compactor.scheduled[session.ConversationID] != nil
			compactor.mu.Unlock()
			if retry != tc.wantRetry {
				t.Errorf("scheduled automatic retry = %t, want %t", retry, tc.wantRetry)
			}
			entries := logger.Snapshot()
			if tc.wantRetry {
				if len(entries) != 2 || entries[0].Level != logs.ERROR || entries[0].Category != logs.LLM_RESPONSE || entries[1].Level != logs.WARN || entries[1].Category != logs.SYSTEM {
					t.Errorf("ordinary failure did not emit expected error and warning: %+v", entries)
				}
			} else if len(entries) != 0 {
				t.Errorf("unavailable route emitted logs: %+v", entries)
			}
		})
	}
}
