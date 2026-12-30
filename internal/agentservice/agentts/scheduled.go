//go:build plugins

// Package agentts binds controlled extensions to the agent business contract.
package agentts

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

const QueryCapability = "agent.query"

// The guest owns its prompt, transcript and continuation. It never receives
// task IDs, delivery handles, route identifiers, usage authority or Go objects.
type step struct {
	Instruction  string        `json:"instruction"`
	LocalTime    string        `json:"localTime"`
	Timezone     string        `json:"timezone"`
	Tools        []core.Tool   `json:"tools"`
	Warning      string        `json:"warning"`
	Continuation *continuation `json:"continuation,omitempty"`
}

type continuation struct {
	State   any      `json:"state"`
	Results []string `json:"results"`
}

type action struct {
	Output *string         `json:"output"`
	Silent bool            `json:"silent"`
	Query  []core.ToolCall `json:"query"`
	State  any             `json:"state"`
}

func decodeAction(value any) (action, error) {
	obj, ok := value.(map[string]any)
	var a action
	raw, err := json.Marshal(value)
	if !ok || err != nil || jsonv2.Unmarshal(raw, &a, jsonv2.RejectUnknownMembers(true)) != nil {
		return action{}, pluginpoc.ErrInvalid
	}
	_, state := obj["state"]
	if len(obj) == 1 && (a.Output != nil || a.Silent) || len(obj) == 2 && len(a.Query) > 0 && state {
		return a, nil
	}
	return action{}, pluginpoc.ErrInvalid
}

type turnKey struct{}

// Only the trusted adapter can associate a dispatch with a turn. A matching
// generation number alone cannot distinguish two independent runtimes.
func BindDependency(ctx context.Context, run *pluginlife.Run, name string) (pluginpoc.ExtensionClient, error) {
	if name != modelservice.Name {
		return nil, nil
	}
	t, _ := ctx.Value(turnKey{}).(*turn)
	if t == nil || run == nil || t.run != run || ctx.Err() != nil || t.live() != nil {
		return nil, pluginpoc.ErrDenied
	}
	return t, nil
}

// One scheduled turn pins one model snapshot across every guest dispatch.
// Only completed model calls contribute to its accounting, even after cancel.
type turn struct {
	run      *pluginlife.Run
	live     func() error
	ext      *pluginpoc.Extension
	models   *modelservice.Client
	snapshot *modelservice.Snapshot
	route    modelservice.Scope
	model    string
	usage    int
	called   bool
}

func (t *turn) WaitsForProvider(op string) bool   { return op == "chat" }
func (t *turn) AllowsLargePayload(op string) bool { return op == "chat" }

func (t *turn) Call(ctx context.Context, op string, input any) (any, error) {
	if op != "chat" || t.called || t.snapshot == nil || ctx.Err() != nil || t.live() != nil {
		return nil, pluginpoc.ErrDenied
	}
	workload, req, err := modelts.DecodeChat(input)
	if err != nil || workload != modelservice.WorkloadDialogue || req.Route != (core.RouteContext{}) {
		return nil, pluginpoc.ErrInvalid
	}
	t.called = true
	req.Route = core.RouteContext{Platform: t.route.Platform, GroupID: t.route.GroupID}
	req.Model, req.UsageModule = t.model, string(workload)
	req.BoundedOutput = true
	if req.MaxTokens <= 0 || req.MaxTokens > 2048 {
		req.MaxTokens = 2048
	}
	var settlement modelservice.Settlement
	ctx = settlement.WithContext(t.models.WithSnapshot(ctx, t.snapshot))
	resp, err := t.models.Dialogue(0).Chat(ctx, req)
	if u, ok := settlement.Completed(resp, err); ok {
		used := u.TotalTokens
		if used == 0 {
			used = u.PromptTokens + u.CompletionTokens
		}
		t.usage += used
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil || t.live() != nil || resp == nil || resp.OutputTruncated {
		return nil, pluginpoc.ErrDenied
	}
	out := *resp
	out.Message.ProviderState = nil
	return out, nil
}

func (t *turn) handle(ctx context.Context, task agentservice.ScheduledTask) (result agentservice.ScheduledResult, err error) {
	defer func() { result.Usage = t.usage }()
	tools := []core.Tool{{Name: agent.StaySilentToolName, Description: "Finish without a notification", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}}
	input := step{Instruction: task.Instruction, LocalTime: task.LocalTime, Timezone: task.Timezone, Warning: task.Warning, Tools: append(tools, task.Tools...)}
	ctx = context.WithValue(ctx, turnKey{}, t)
	// Every continuation consumes at least one of the trusted task's four
	// queries. There is no guest-controlled request identifier or global state.
	for {
		if err := t.live(); err != nil {
			return result, err
		}
		t.called = false
		value, err := t.ext.CallService(ctx, agentservice.Name, "scheduled", input)
		if err != nil {
			return result, err
		}
		a, err := decodeAction(value)
		if err != nil {
			return result, err
		}
		if a.Output != nil {
			result.Output = *a.Output
			return result, nil
		}
		if a.Silent {
			result.Silent = true
			return result, nil
		}
		if len(a.Query) > 4 {
			return result, pluginpoc.ErrQuota
		}
		names := make([]string, len(a.Query))
		for i, call := range a.Query {
			names[i] = call.Function.Name
		}
		if err := t.live(); err != nil {
			return result, err
		}
		if err := t.ext.CheckCapability(ctx, QueryCapability, "authorize", names); err != nil {
			return result, err
		}
		values, notice, err := task.Query(a.Query)
		if err != nil {
			return result, err
		}
		input.Warning = notice
		input.Continuation = &continuation{State: a.State, Results: values}
	}
}

func Provide(run *pluginlife.Run, ext *pluginpoc.Extension, instance string, controller *security.Controller, log *logs.Store) error {
	if !ext.BoundTo(run) || ext.Identity().Instance != instance || ext.GrantDone() == nil {
		return pluginpoc.ErrDenied
	}
	prepare := func(ctx context.Context, route modelservice.Scope, live func() error) (string, agentservice.ScheduledHandler, error) {
		t := &turn{run: run, live: live, ext: ext, route: route}
		// ServiceByName returns an empty handle for undeclared dependencies.
		if run.ServiceByName(modelservice.Name).Available() {
			t.models = modelservice.ForRun(run)
			t.snapshot = t.models.Snapshot(ctx)
			target, err := t.snapshot.Resolve(ctx, modelservice.WorkloadDialogue, route)
			if err != nil {
				return "", nil, errors.New("定时任务的模型路由不可用")
			}
			t.model = target.UpstreamModel
		}
		return t.model, t.handle, nil
	}
	return agentservice.ProvideGuarded(run, instance, controller, log, prepare, ext.Valid, ext.GrantDone())
}
