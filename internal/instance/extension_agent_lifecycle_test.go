//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// A native test model lets a completed answer race cancellation, even when a
// real HTTP transport would already have abandoned the response body.
type taskModel struct {
	modelservice.Session
	consumer string
	scope    modelservice.Scope
	chat     func(context.Context, core.ChatRequest) *core.ChatResponse
}

func (*taskModel) CatalogRevision() int64 { return 1 }
func (s *taskModel) Resolve(_ context.Context, _ modelservice.Workload, scope modelservice.Scope) (modelservice.Target, error) {
	s.scope = scope
	return modelservice.Target{UpstreamModel: "model-" + scope.GroupID}, nil
}
func (s *taskModel) Chat(ctx context.Context, workload modelservice.Workload, req core.ChatRequest, _ time.Duration, _ func(context.Context, string) error) (*core.ChatResponse, error) {
	caller, ok := pluginlife.ServiceCallerFromContext(ctx)
	consumer := s.consumer
	if consumer == "" {
		consumer = "community-agent"
	}
	if !ok || caller.ConsumerID != consumer || workload != modelservice.WorkloadDialogue || req.Route.Platform != s.scope.Platform || req.Route.GroupID != s.scope.GroupID || req.Model != "model-"+s.scope.GroupID || req.UsageModule != "dialogue" || !req.BoundedOutput || req.MaxTokens != 2048 {
		return nil, pluginlife.ErrOperation
	}
	return s.chat(ctx, req), nil
}

func taskAgent(t *testing.T, capture func() *taskModel) (*Runtime, *agentservice.Client, AgentExtensionAdapterConfig) {
	t.Helper()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(*runtimeBuild) error { return nil })
	id := create(t, m, "agent-lifetime").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	ctx := t.Context()
	if err := graph.Register(ctx, pluginlife.Definition{ID: "task-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return capture(), nil })
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	cfg := agentFixture(t, rt, func(context.Context, pluginpoc.CapabilityRequest) (string, error) { return "true", nil })
	if err := m.RegisterControlledAgent(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	client := new(agentservice.Client)
	if err := graph.Register(ctx, agentservice.LegacyConsumer("test", client), true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	return rt, client, cfg
}

func taskAnswer(text string) *core.ChatResponse {
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: text}, Usage: &core.Usage{PromptTokens: 3, CompletionTokens: 4}}
}
func taskQuery(id string) *core.ChatResponse {
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: id, Type: "function", Function: core.ToolCallFunction{Name: "forecast", Arguments: "{}"}}}}, Usage: &core.Usage{TotalTokens: 5}}
}

func TestPluginScheduledTypeScriptConcurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var snapshots, queries atomic.Int32
	_, client, _ := taskAgent(t, func() *taskModel {
		snapshots.Add(1)
		var first string
		return &taskModel{chat: func(_ context.Context, req core.ChatRequest) *core.ChatResponse {
			group := req.Route.GroupID
			if len(req.Messages) == 2 {
				if first != "" || !strings.Contains(fmt.Sprint(req.Messages[1].Content), "request-"+group) {
					t.Error("mixed task or repeated first call")
				}
				first = group
				reply := taskQuery("shared-id")
				reply.Message.ProviderState = &core.ProviderState{Content: json.RawMessage(`"private-` + group + `"`)}
				return reply
			}
			if first != group || len(req.Messages) != 4 || req.Messages[3].ToolCallID != "shared-id" || req.Messages[3].Content != "result-"+group ||
				req.Messages[2].ProviderState == nil || string(req.Messages[2].ProviderState.Content) != `"private-`+group+`"` {
				t.Error("crossed transcripts, native continuation states or snapshots")
			}
			return taskAnswer("answer-" + group)
		}}
	})
	// The scheduler serializes generation. Call its public client concurrently
	// to force two different continuations to overlap outside the VM.
	both := make(chan struct{})
	var tasks sync.WaitGroup
	for _, group := range []string{"north", "south"} {
		tasks.Go(func() {
			input := agentservice.ScheduledInput{TaskID: group, Instruction: "request-" + group, Scope: modelservice.Scope{Platform: "test", GroupID: group}, Tools: []agentservice.ScheduledTool{{
				Definition: core.Tool{Name: "forecast"}, Call: func(ctx context.Context, _ string) (string, error) {
					if queries.Add(1) == 2 {
						close(both)
					}
					select {
					case <-both:
						return "result-" + group, nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				},
			}}}
			out, err := client.RunScheduledAgent(ctx, input)
			if err != nil || out != (agentservice.ScheduledResult{Output: "answer-" + group, Model: "model-" + group, Usage: 12}) || snapshots.Load() != 2 || queries.Load() != 2 {
				t.Errorf("%s: %+v err=%v snapshots=%d queries=%d", group, out, err, snapshots.Load(), queries.Load())
			}
		})
	}
	tasks.Wait()
}

type taskOutputClassifier struct{}

func (taskOutputClassifier) Classify(_ context.Context, in security.ClassificationInput) (security.ClassificationResult, error) {
	if in.Stage == security.StageModelOutput {
		return security.ClassificationResult{Category: security.RiskCategoryPromptInjection, RiskLevel: security.RiskLevelHigh, Reason: "private"}, nil
	}
	return security.ClassificationResult{Category: security.RiskCategoryNone, RiskLevel: security.RiskLevelNone, Reason: "clean"}, nil
}

func TestPluginScheduledTypeScriptFailure(t *testing.T) {
	var calls, queries atomic.Int32
	rt, client, _ := taskAgent(t, func() *taskModel {
		return &taskModel{chat: func(_ context.Context, req core.ChatRequest) *core.ChatResponse {
			calls.Add(1)
			switch req.Route.GroupID {
			case "limit":
				return taskQuery("q")
			case "invalid":
				resp := taskQuery("q")
				resp.Message.ToolCalls = append(resp.Message.ToolCalls, core.ToolCall{ID: "invalid", Function: core.ToolCallFunction{Name: "forecast", Arguments: "[]"}})
				return resp
			case "silent":
				resp := taskQuery("q")
				resp.Message.ToolCalls[0].Function.Name = "stay_silent"
				return resp
			case "unsafe-parts":
				resp := taskAnswer("")
				resp.Message.Content = []core.ContentPart{{Type: "text", Text: "part"}, {Type: "text", Text: "two"}}
				return resp
			case "truncated":
				resp := taskAnswer("partial")
				resp.OutputTruncated = true
				return resp
			}
			return taskAnswer("unreviewed")
		}}
	})
	rt.security.SetClassifier(taskOutputClassifier{})
	rt.security.SetMode(security.ControlModeAggressive)
	for _, tc := range []struct {
		mode           string
		calls, queries int32
		tokens         int
	}{
		{"invalid", 1, 0, 5}, {"silent", 1, 0, 5}, {"limit", 5, 4, 25}, {"unsafe", 1, 0, 7}, {"unsafe-parts", 1, 0, 7}, {"truncated", 1, 0, 7},
	} {
		calls.Store(0)
		queries.Store(0)
		input := agentservice.ScheduledInput{TaskID: tc.mode, Instruction: "weather", Preview: true, Scope: modelservice.Scope{Platform: "test", GroupID: tc.mode}, Tools: []agentservice.ScheduledTool{{
			Definition: core.Tool{Name: "forecast"}, Call: func(context.Context, string) (string, error) { queries.Add(1); return "rain", nil },
		}}}
		out, err := client.RunScheduledAgent(t.Context(), input)
		silent := tc.mode == "silent"
		if (err == nil) != silent || out.Silent != silent || out.Output != "" || out.Usage != tc.tokens || calls.Load() != tc.calls || queries.Load() != tc.queries || (strings.HasPrefix(tc.mode, "unsafe") && !strings.Contains(fmt.Sprint(err), string(security.StageModelOutput))) {
			t.Fatalf("%s: %+v err=%v calls=%d queries=%d", tc.mode, out, err, calls.Load(), queries.Load())
		}
	}
}

func TestPluginScheduledTypeScriptRetirement(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline", "agent", "model", "revoke", "query"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			var calls, queries atomic.Int32
			entered := make(chan struct{})
			hold := func(call context.Context) {
				close(entered)
				select {
				case <-call.Done():
				case <-ctx.Done():
					t.Error("cancellation did not reach operation")
				}
			}
			rt, client, cfg := taskAgent(t, func() *taskModel {
				return &taskModel{chat: func(call context.Context, req core.ChatRequest) *core.ChatResponse {
					switch calls.Add(1) {
					case 1:
						return taskQuery("q")
					case 2:
						if mode != "query" {
							hold(call)
							return taskAnswer("late")
						}
					}
					if len(req.Messages) != 2 {
						t.Error("old transcript replayed")
					}
					return taskAnswer("fresh")
				}}
			})
			graph := rt.assembly.lifecycle
			prior := adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Active)
			input := agentservice.ScheduledInput{TaskID: "weather", Instruction: "weather", Scope: modelservice.Scope{Platform: "test", GroupID: "north"}, Tools: []agentservice.ScheduledTool{{
				Definition: core.Tool{Name: "forecast"}, Call: func(call context.Context, _ string) (string, error) {
					queries.Add(1)
					if mode == "query" {
						hold(call)
					}
					return "rain", nil
				},
			}}}
			call, stop := context.WithCancel(ctx)
			defer stop()
			if mode == "deadline" {
				var release context.CancelFunc
				call, release = context.WithTimeout(call, 1500*time.Millisecond)
				defer release()
			}
			done := make(chan struct{})
			var result agentservice.ScheduledResult
			var failure error
			go func() { defer close(done); result, failure = client.RunScheduledAgent(call, input) }()
			select {
			case <-entered:
			case <-done:
				t.Fatalf("ended too early: %+v %v", result, failure)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var restart string
			var want error
			switch mode {
			case "cancel":
				stop()
				want = context.Canceled
			case "deadline":
				want = context.DeadlineExceeded
			case "agent", "model":
				restart = cfg.Identity.PluginID
				if mode == "model" {
					restart = "task-model"
				}
				if err := graph.Disable(restart); err != nil {
					t.Fatal(err)
				}
				want = pluginlife.ErrRetired
			case "revoke", "query":
				grant := pluginpoc.CapabilityIdentity(cfg.Identity)
				grant.Generation = prior.Generation
				if !cfg.Gate.Revoke(grant) {
					t.Fatal("cannot revoke current grant")
				}
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			tokens, count := 12, int32(2)
			if mode == "query" {
				tokens, count = 5, 1
			}
			if failure == nil || (want != nil && !errors.Is(failure, want)) || result != (agentservice.ScheduledResult{Model: "model-north", Usage: tokens}) || queries.Load() != 1 || calls.Load() != count {
				t.Fatalf("late %+v %v calls=%d queries=%d", result, failure, calls.Load(), queries.Load())
			}
			if mode == "revoke" || mode == "query" {
				if out, err := client.RunScheduledAgent(ctx, input); err == nil || out.Output != "" || calls.Load() != count {
					t.Fatalf("reused grant: %+v err=%v", out, err)
				}
				restart = cfg.Identity.PluginID
				if err := graph.Disable(restart); err != nil {
					t.Fatal(err)
				}
			}
			if restart != "" {
				if err := graph.Enable(ctx, restart); err != nil {
					t.Fatal(err)
				}
				adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
				if adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Active).Generation == prior.Generation {
					t.Fatal("old agent run revived")
				}
			}
			if out, err := client.RunScheduledAgent(ctx, input); err != nil || out.Output != "fresh" || out.Usage != 7 || queries.Load() != 1 || calls.Load() != count+1 {
				t.Fatalf("recovery: %+v %v calls=%d queries=%d", out, err, calls.Load(), queries.Load())
			}
		})
	}
}
