package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

type interruptedSession struct {
	modelservice.Session
	started chan struct{}
	fail    bool
}

func (*interruptedSession) CatalogRevision() int64 { return 1 }

func (*interruptedSession) Resolve(context.Context, modelservice.Workload, modelservice.Scope) (modelservice.Target, error) {
	return modelservice.Target{UpstreamModel: "synthetic-model"}, nil
}

func (s *interruptedSession) Chat(ctx context.Context, _ modelservice.Workload, _ core.ChatRequest, _ time.Duration, _ func(context.Context, string) error) (*core.ChatResponse, error) {
	if s.started != nil {
		close(s.started)
		<-ctx.Done()
	}
	out := &core.ChatResponse{
		Message: core.ChatMessage{Content: "late", ToolCalls: []core.ToolCall{{ID: "late"}}},
		Usage:   &core.Usage{PromptTokens: 12, CompletionTokens: 6, TotalTokens: 18},
	}
	if s.fail {
		return out, ctx.Err()
	}
	return out, nil
}

func TestModelServiceSettlesWithoutReturningLateResult(t *testing.T) {
	for _, reason := range []string{"caller", "provider", "consumer", "failed", "during commit", "wrapped stream"} {
		t.Run(reason, func(t *testing.T) {
			var commits, releases atomic.Int32
			committing, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/billing/llm/reservations":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Decision: billing.DecisionReserved, ReservationID: "reservation"}})
					return
				case strings.HasSuffix(r.URL.Path, "/commit"):
					commits.Add(1)
					if reason == "during commit" {
						close(committing)
						<-proceed
					}
					var payload map[string]int64
					if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["actual_minor"] != 24 {
						t.Error("wrong settlement amount")
					}
				case strings.HasSuffix(r.URL.Path, "/release"):
					releases.Add(1)
				default:
					t.Errorf("unexpected billing request: %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{BalanceMinor: 100}})
			}))
			defer server.Close()
			defer resume()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			life := pluginlife.New(t.Context(), nil)
			defer life.Close()
			s := &interruptedSession{started: make(chan struct{}), fail: reason == "failed"}
			started := s.started
			if reason == "during commit" {
				started, s.started = committing, nil
			}
			var client modelservice.Client
			consumer := modelservice.LegacyConsumer("test", &client)
			provider := pluginlife.Definition{
				ID: "test-provider", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
				Activate: func(_ context.Context, run *pluginlife.Run) error {
					return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return s, nil })
				},
			}
			for _, def := range []pluginlife.Definition{provider, consumer} {
				if err := life.Register(ctx, def, true); err != nil {
					t.Fatal(err)
				}
			}
			prompt, completion := int64(1_000_000), int64(2_000_000)
			e := &Engine{BillingClient: billing.NewClient(server.URL, "synthetic-token", time.Second), BillingConfig: billing.Config{
				Enabled: true, Timeout: time.Second, CustomPromptPricePerMillion: &prompt, CustomCompletionPricePerMillion: &completion,
			}}
			state := &BillingRunState{BillingActive: true}
			model := client.Dialogue(time.Second)
			var delegate core.LLMProvider = model
			var request core.ChatRequest
			if reason == "wrapped stream" {
				snapshot := client.Snapshot(ctx)
				target, err := snapshot.Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{})
				if err != nil {
					t.Fatal(err)
				}
				ctx = client.WithSnapshot(ctx, snapshot)
				request.Model = target.UpstreamModel
				delegate = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
					return model.Stream(ctx, req, func(context.Context, string) error { return nil })
				})
			}
			call, err := e.Billing().Prepare(ctx, state, delegate, request, "test")
			if err != nil {
				t.Fatal(err)
			}
			type settledResponse struct {
				response       *core.ChatResponse
				err, commitErr error
			}
			done := make(chan settledResponse, 1)
			go func() {
				out, err, commitErr := call.Chat(runCanceled)
				done <- settledResponse{out, err, commitErr}
			}()
			receiveInjection(t, started)
			wantErr := pluginlife.ErrRetired
			if reason == "caller" {
				cancel()
				wantErr = context.Canceled
			} else {
				id := provider.ID
				if reason == "consumer" {
					id = consumer.ID
				}
				if err := life.Disable(id); err != nil {
					t.Fatal(err)
				}
			}
			resume()
			got := receiveInjection(t, done)
			wait, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			if got.response != nil || !errors.Is(got.err, wantErr) || got.commitErr != nil || !state.Wait(wait) {
				t.Fatalf("late response or settlement failure: %+v", got)
			}
			want := 1
			if s.fail {
				want = 0
			}
			if int(commits.Load()) != want || int(releases.Load()) != 1-want || state.Usage().TotalTokens != 18*want || state.Receipt().IterationsBilled != want {
				t.Fatalf("commits=%d releases=%d usage=%+v receipt=%+v", commits.Load(), releases.Load(), state.Usage(), state.Receipt())
			}
		})
	}
}
