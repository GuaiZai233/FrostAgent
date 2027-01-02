package agentservice

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func scheduledGraph(t *testing.T, activate func(context.Context, *pluginlife.Run) error) (*pluginlife.Manager, *Client) {
	t.Helper()
	graph := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() {
		if err := graph.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: "fixture", Version: "test", Source: pluginlife.Native,
		ProvidesServices: []string{Name}, Activate: activate,
	}, true); err != nil {
		t.Fatal(err)
	}
	client := new(Client)
	if err := graph.Register(t.Context(), LegacyConsumer("test", client), true); err != nil {
		t.Fatal(err)
	}
	return graph, client
}

func scheduledProvider(controller *security.Controller, handler ScheduledHandler) func(context.Context, *pluginlife.Run) error {
	return func(_ context.Context, run *pluginlife.Run) error {
		return Provide(run, "instance", controller, nil, func(context.Context, modelservice.Scope) (string, ScheduledHandler, error) {
			return "selected", handler, nil
		})
	}
}

func queryCall(id string) core.ToolCall {
	return core.ToolCall{ID: id, Function: core.ToolCallFunction{Name: "query", Arguments: "{}"}}
}

func TestScheduledRejectsForwardedGrant(t *testing.T) {
	// Separate managers can issue identical plugin IDs and generation numbers.
	// A raw service must not forward an opaque request into the other instance.
	calls := 0
	_, other := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(_ context.Context, task ScheduledTask) (ScheduledResult, error) {
		calls++
		return ScheduledResult{Output: task.Instruction}, nil
	}))
	foreign := other.run.Load().ServiceByName(Name)
	_, relay := scheduledGraph(t, func(_ context.Context, run *pluginlife.Run) error {
		return run.ProvideService(Name, map[string]pluginlife.Handler{
			"scheduled": func(ctx context.Context, value any) (any, error) {
				b, err := json.Marshal(value)
				if err != nil || string(b) != "{}" {
					t.Error("native request exposed data to a JSON provider")
				}
				return foreign.CallOperation(ctx, "scheduled", value)
			},
		})
	})
	if relay.run.Load().Generation != other.run.Load().Generation {
		t.Fatal("fixture did not reuse the generation counter")
	}
	out, err := relay.RunScheduledAgent(t.Context(), ScheduledInput{TaskID: "task", Instruction: "private"})
	if err == nil || out != (ScheduledResult{}) || calls != 0 {
		t.Fatalf("foreign provider saw the task: result=%+v calls=%d err=%v", out, calls, err)
	}
	if _, err := foreign.CallOperation(t.Context(), "scheduled", map[string]any{"TaskID": "task", "Preview": true}); !errors.Is(err, pluginlife.ErrOperation) || calls != 0 {
		t.Fatalf("accepted serialized authority: %v", err)
	}
}

func TestScheduledProviderReviewsEveryStage(t *testing.T) {
	for _, reject := range []security.WatchdogStage{security.StageIngress, security.StageToolArgument, security.StageToolResult, security.StageModelOutput, ""} {
		t.Run(string(reject), func(t *testing.T) {
			type privateKey struct{}
			controller := security.NewController(t.TempDir())
			controller.SetMode(security.ControlModeAggressive)
			controller.SetClassifier(classifierFunc(func(_ context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
				if in.Principal.Platform != "system" || in.Principal.UserID != "instance/task" || in.Instance != "instance" {
					t.Errorf("unexpected task identity: %+v", in.Principal)
				}
				level := security.RiskLevelMedium
				if in.Stage == reject {
					level = security.RiskLevelHigh
				}
				return security.ClassificationResult{RiskLevel: level, Category: security.RiskCategoryPromptInjection, Reason: "private-diagnostic"}, nil
			}))
			var handled, queried int
			var saved ScheduledTask
			_, client := scheduledGraph(t, scheduledProvider(controller, func(ctx context.Context, task ScheduledTask) (ScheduledResult, error) {
				handled++
				saved = task
				if ctx.Value(privateKey{}) != nil || task.Warning != security.MediumRiskWarningNotice || len(task.Tools) != 1 {
					t.Fatal("bad provider context or warning")
				}
				task.Tools[0].Parameters["nested"].(map[string]any)["key"] = "changed"
				values, warning, err := task.Query([]core.ToolCall{queryCall("q")})
				if reject == security.StageToolArgument || reject == security.StageToolResult {
					if err == nil || len(values) != 0 || warning != "" {
						t.Error("released an unreviewed connector result")
					}
					// An implementation cannot swallow a connector failure as silence.
					return ScheduledResult{Usage: 7, Silent: true}, nil
				}
				if err != nil || len(values) != 1 || values[0] != "result" || warning != task.Warning {
					t.Fatalf("unexpected query: %v %q %v", values, warning, err)
				}
				return ScheduledResult{Output: " draft ", Usage: 7, Model: "wrong"}, nil
			}))
			nested := map[string]any{"key": "original"}
			input := ScheduledInput{TaskID: "task", Instruction: "instruction", Preview: true, Tools: []ScheduledTool{{
				Definition: core.Tool{Name: "query", Parameters: map[string]any{"nested": nested}},
				Call: func(context.Context, string) (string, error) {
					queried++
					return "result", nil
				},
			}}}
			out, err := client.RunScheduledAgent(context.WithValue(t.Context(), privateKey{}, "private"), input)
			if reject == "" {
				if err != nil || out.Output != "draft" {
					t.Fatalf("reviewed result=%+v err=%v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), string(reject)) || strings.Contains(err.Error(), "private") || out.Output != "" || out.Silent {
				t.Fatalf("rejected result=%+v err=%v", out, err)
			}
			if saved.Query != nil {
				if values, _, err := saved.Query([]core.ToolCall{queryCall("late")}); !errors.Is(err, pluginlife.ErrRetired) || len(values) != 0 {
					t.Fatalf("retained query succeeded: %v %v", values, err)
				}
			}
			wantCalls, wantQueries := 1, 1
			if reject == security.StageIngress {
				wantCalls, wantQueries = 0, 0
			} else if reject == security.StageToolArgument {
				wantQueries = 0
			}
			if handled != wantCalls || queried != wantQueries || out.Model != "selected" || out.Usage != wantCalls*7 || nested["key"] != "original" {
				t.Fatalf("handled=%d queried=%d result=%+v schema=%v", handled, queried, out, nested)
			}
			if events, err := controller.Audit.List(10); err != nil || len(events) != 0 {
				t.Fatalf("preview wrote audit data: %v, %v", events, err)
			}
		})
	}
}

func TestScheduledRetirementDrainsAndPreservesUsage(t *testing.T) {
	for _, stop := range []string{"fixture", ConsumerID} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered := make(chan struct{})
			var handled atomic.Int32
			graph, client := scheduledGraph(t, scheduledProvider(security.NewController(t.TempDir()), func(ctx context.Context, task ScheduledTask) (ScheduledResult, error) {
				if handled.Add(1) == 1 {
					close(entered)
					<-ctx.Done()
					if _, _, err := task.Query([]core.ToolCall{queryCall("late")}); err == nil {
						t.Error("late query accepted")
					}
					return ScheduledResult{Output: "late", Silent: true, Usage: 19}, nil
				}
				return ScheduledResult{Output: "fresh"}, nil
			}))
			old := ForRun(client.run.Load())
			input := ScheduledInput{TaskID: "task", Tools: []ScheduledTool{{Definition: core.Tool{Name: "query"}, Call: func(context.Context, string) (string, error) {
				t.Error("retired connector executed")
				return "", nil
			}}}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				out, err := client.RunScheduledAgent(ctx, input)
				if !errors.Is(err, pluginlife.ErrRetired) || out != (ScheduledResult{Model: "selected", Usage: 19}) {
					t.Errorf("retired result=%+v err=%v", out, err)
				}
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := graph.Disable(stop); err != nil {
				t.Fatal(err)
			}
			<-done
			if err := graph.Enable(ctx, stop); err != nil {
				t.Fatal(err)
			}
			if _, err := old.RunScheduledAgent(ctx, input); !errors.Is(err, pluginlife.ErrRetired) {
				t.Fatalf("old client rebound: %v", err)
			}
			if out, err := client.RunScheduledAgent(ctx, input); err != nil || out.Output != "fresh" || handled.Load() != 2 {
				t.Fatalf("fresh result=%+v err=%v calls=%d", out, err, handled.Load())
			}
		})
	}
}
