package agentservice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestScheduledQueryLimitsAndFailure(t *testing.T) {
	connectorErr := errors.New("fixture connector unavailable")
	for _, tc := range []struct {
		name     string
		calls    []core.ToolCall
		wantHits int
	}{
		{"duplicate", []core.ToolCall{queryCall("a"), queryCall("a")}, 0},
		{"unknown", []core.ToolCall{queryCall("a"), {ID: "b", Function: core.ToolCallFunction{Name: "send_message"}}}, 0},
		{"invalid object", []core.ToolCall{queryCall("a"), {ID: "b", Function: core.ToolCallFunction{Name: "query", Arguments: "[]"}}}, 0},
		{"too many", []core.ToolCall{queryCall("a"), queryCall("b"), queryCall("c"), queryCall("d"), queryCall("e")}, 0},
		{"connector failure", []core.ToolCall{queryCall("a"), queryCall("b")}, 1},
		{"oversized result", []core.ToolCall{queryCall("a")}, 1},
		{"concurrent batches", nil, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			_, client := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(_ context.Context, task ScheduledTask) (ScheduledResult, error) {
				if tc.calls != nil {
					if results, _, err := task.Query(tc.calls); err == nil || len(results) != 0 {
						t.Errorf("invalid batch succeeded: %v %v", results, err)
					}
				} else {
					var wg sync.WaitGroup
					var successes atomic.Int32
					for range 8 {
						wg.Go(func() {
							if results, _, err := task.Query([]core.ToolCall{queryCall("q")}); err == nil && len(results) == 1 && results[0] == "ok" {
								successes.Add(1)
							}
						})
					}
					wg.Wait()
					if successes.Load() != 4 {
						t.Errorf("unexpected successful queries: %d", successes.Load())
					}
				}
				if _, _, err := task.Query([]core.ToolCall{queryCall("retry")}); err == nil {
					t.Error("continued after failed query")
				}
				return ScheduledResult{Output: "ignore failure", Usage: 3}, nil
			}))
			out, err := client.RunScheduledAgent(t.Context(), ScheduledInput{TaskID: "task", Tools: []ScheduledTool{{
				Definition: core.Tool{Name: "query"}, Call: func(context.Context, string) (string, error) {
					hits.Add(1)
					switch tc.name {
					case "connector failure":
						return "private", connectorErr
					case "oversized result":
						return strings.Repeat("x", 8193), nil
					}
					return "ok", nil
				},
			}}})
			if err == nil || out != (ScheduledResult{Model: "selected", Usage: 3}) || int(hits.Load()) != tc.wantHits {
				t.Fatalf("result=%+v err=%v queries=%d", out, err, hits.Load())
			}
			if tc.name == "connector failure" && !errors.Is(err, connectorErr) {
				t.Fatalf("lost connector error: %v", err)
			}
		})
	}
}

func TestScheduledRejectsMissingControllerAndLockedTask(t *testing.T) {
	controller := security.NewController(t.TempDir())
	if err := controller.Access.Lock(security.Principal{Platform: "system", UserID: "instance/task"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	handler := func(context.Context, ScheduledTask) (ScheduledResult, error) {
		t.Fatal("missing controller or locked task reached provider")
		return ScheduledResult{}, nil
	}
	_, client := scheduledGraph(t, func(ctx context.Context, run *pluginlife.Run) error {
		if err := scheduledProvider(nil, handler)(ctx, run); !errors.Is(err, pluginlife.ErrOperation) {
			t.Fatalf("accepted missing controller: %v", err)
		}
		return scheduledProvider(controller, handler)(ctx, run)
	})
	for _, input := range []ScheduledInput{{}, {TaskID: "task"}, {TaskID: "task", Preview: true}} {
		if out, err := client.RunScheduledAgent(t.Context(), input); err == nil || out.Output != "" || out.Silent {
			t.Errorf("accepted invalid or locked task: %+v, %v", out, err)
		}
	}
}

func TestScheduledHandlerDrainsUnfinishedQuery(t *testing.T) {
	entered, drained, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	_, client := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(ctx context.Context, task ScheduledTask) (ScheduledResult, error) {
		go func() {
			defer close(done)
			values, _, err := task.Query([]core.ToolCall{queryCall("q")})
			if err == nil || len(values) != 0 {
				t.Error("unfinished query exposed data")
			}
		}()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Error("query did not start")
		}
		return ScheduledResult{Silent: true, Usage: 5}, nil
	}))
	out, err := client.RunScheduledAgent(t.Context(), ScheduledInput{TaskID: "task", Tools: []ScheduledTool{{
		Definition: core.Tool{Name: "query"}, Call: func(ctx context.Context, _ string) (string, error) {
			close(entered)
			<-ctx.Done()
			close(drained)
			return "private", nil
		},
	}}})
	select {
	case <-drained:
	default:
		t.Fatal("handler returned without draining connector")
	}
	<-done
	if err == nil || out != (ScheduledResult{Model: "selected", Usage: 5}) {
		t.Fatalf("unfinished query: result=%+v err=%v", out, err)
	}
}

func TestScheduledRecoveredConnectorPanicFailsTurn(t *testing.T) {
	_, client := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(_ context.Context, task ScheduledTask) (ScheduledResult, error) {
		func() {
			defer func() { _ = recover() }()
			_, _, _ = task.Query([]core.ToolCall{queryCall("q")})
		}()
		return ScheduledResult{Silent: true, Usage: 5}, nil
	}))
	out, err := client.RunScheduledAgent(t.Context(), ScheduledInput{TaskID: "task", Tools: []ScheduledTool{{
		Definition: core.Tool{Name: "query"}, Call: func(context.Context, string) (string, error) {
			panic("fixture connector panic")
		},
	}}})
	if !errors.Is(err, pluginlife.ErrOperation) || out != (ScheduledResult{Model: "selected", Usage: 5}) {
		t.Fatalf("recovered connector panic: result=%+v err=%v", out, err)
	}
}

func TestScheduledCanceledQueryReturnsNoData(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, client := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(_ context.Context, task ScheduledTask) (ScheduledResult, error) {
		values, _, err := task.Query([]core.ToolCall{queryCall("first"), queryCall("second")})
		if err == nil || len(values) != 0 {
			t.Error("released connector data after cancellation")
		}
		return ScheduledResult{Output: "late", Usage: 4}, nil
	}))
	var hits int
	out, err := client.RunScheduledAgent(ctx, ScheduledInput{TaskID: "task", Tools: []ScheduledTool{{
		Definition: core.Tool{Name: "query"}, Call: func(context.Context, string) (string, error) {
			hits++
			cancel()
			return "private", nil
		},
	}}})
	if !errors.Is(err, context.Canceled) || out != (ScheduledResult{Model: "selected", Usage: 4}) || hits != 1 {
		t.Fatalf("canceled result=%+v err=%v queries=%d", out, err, hits)
	}
}
