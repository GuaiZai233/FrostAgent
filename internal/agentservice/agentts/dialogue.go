//go:build plugins

package agentts

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const DialogueCapability = "agent.dialogue"

// The authorization handler sees only this identity. The guest receives it
// together with the reviewed text only after explicit approval for this turn.
type dialogueIdentity struct {
	SessionID string `json:"sessionId"`
	Platform  string `json:"platform"`
	ActorID   string `json:"actorId"`
}

type dialogueStep struct {
	dialogueIdentity
	Text         string        `json:"text"`
	Tools        []core.Tool   `json:"tools"`
	Warning      string        `json:"warning"`
	Continuation *continuation `json:"continuation,omitempty"`
}

// DialogueProvider binds the controlled dialogue artifact's model dependency
// to the same instance as its billing, security and tool policies.
type DialogueProvider struct {
	Scope      *runtimescope.Scope
	Controller *security.Controller
	Client     *billing.Client
	Tools      func(context.Context, agentservice.DialogueTurn) (context.Context, *toolruntime.Snapshot)
}

func (p DialogueProvider) Provide(run *pluginlife.Run, ext *pluginpoc.Extension) error {
	if p.Scope == nil || p.Tools == nil || !ext.BoundTo(run) || ext.Identity().Instance != p.Scope.InstanceID() || ext.GrantDone() == nil {
		return pluginpoc.ErrDenied
	}
	id, log := p.Scope.InstanceID(), p.Scope.Log()
	limit := p.Scope.PositiveInt("AGENT_MAX_ITERATIONS", agentservice.DefaultMaxIterations)
	config := billing.LoadConfig(p.Scope.Getenv)
	charges := agentservice.NewBilling(p.Client, config, log).TrackWorkers(run)
	model := run.ServiceByName(modelservice.Name)
	valid := func() bool { return ext.Valid() && model.Available() }
	handle := func(ctx context.Context, in agentservice.DialogueTurn) agentservice.Delivery {
		if config.Enabled != (in.Billing != nil) || config.Enabled && p.Client == nil {
			return agentservice.Delivery{Silent: true, Error: pluginlife.ErrOperation}
		}
		identity := dialogueIdentity{SessionID: in.SessionID, Platform: in.Actor.Platform, ActorID: in.Actor.UserID}
		if err := ext.CheckCapability(ctx, DialogueCapability, "authorize", identity); err != nil {
			return agentservice.Delivery{Silent: true, Error: pluginpoc.ErrDenied}
		}
		d := &dialogue{
			turn: turn{run: run, ext: ext, route: in.Scope, models: modelservice.ForRun(run)},
			in:   in, gate: agentservice.NewGate(p.Controller, log, in.Actor, id, in.SessionID, false), billing: charges,
		}
		d.live = func() error { return d.check(ctx) }
		d.chat = d.billedChat
		out := d.dispatch(ctx, p, identity, limit)
		if in.Billing != nil {
			charges.Wait(ctx, in.Billing)
		}
		out.Usage = d.completed
		return out
	}
	return agentservice.ProvideGuardedDialogue(run, id, p.Controller, log, handle, nil, valid, ext.GrantDone())
}

// Recheck even after queueing for the VM. A pending step may hold text or
// reviewed tool results for a principal who has since lost access.
func AuthorizeDialogueCall(ctx context.Context, operation string) error {
	t, _ := ctx.Value(turnKey{}).(*turn)
	if operation != "service:"+agentservice.Name || t == nil || t.live() != nil {
		return pluginpoc.ErrDenied
	}
	return nil
}

type dialogue struct {
	turn
	in        agentservice.DialogueTurn
	gate      agentservice.Gate
	billing   agentservice.Billing
	iteration int
	completed core.Usage
	modelErr  error
	toolCtx   context.Context
	catalog   *toolruntime.Snapshot
	results   map[string]bool
}

func (d *dialogue) check(ctx context.Context) error {
	if err := d.in.Live(); err != nil {
		return err
	}
	// An earlier tool result can remain in the guest transcript. Recheck its
	// original registration and session grant after review, VM queueing and
	// reservation waits, before releasing the continuation to either provider.
	for name := range d.results {
		if !d.catalog.Available(d.toolCtx, name) {
			return pluginpoc.ErrDenied
		}
	}
	if err := d.gate.CheckAccess(ctx); err != nil {
		return err
	}
	return d.in.Live()
}

func (d *dialogue) billedChat(ctx context.Context, req core.ChatRequest) (resp *core.ChatResponse, err error) {
	// The bridge returns only safe VM errors. Retain the native failure for
	// the trusted consumer; never let the guest turn a failed charge into success.
	defer func() { d.modelErr = err }()
	call, err := d.billing.PrepareWithAccess(ctx, d.in.Billing, d.models.Dialogue(120*time.Second), req, fmt.Sprintf("iter %d", d.iteration+1), d.check)
	if err != nil {
		return nil, err
	}
	defer call.Cancel()
	resp, err, commitErr := call.Chat(func(context.Context) bool { return d.in.Live() != nil })
	var usage core.Usage
	var rejected *agentservice.RejectedResponse
	if errors.As(err, &rejected) {
		usage = rejected.Usage()
		if errors.Is(err, security.ErrLocked) {
			d.gate.RejectResponse(rejected, err)
		}
	} else if resp != nil && resp.Usage != nil {
		usage = *resp.Usage
	}
	d.completed.PromptTokens += usage.PromptTokens
	d.completed.CompletionTokens += usage.CompletionTokens
	d.completed.TotalTokens += usage.TotalTokens
	if err != nil {
		return nil, err
	}
	if commitErr != nil {
		return nil, commitErr
	}
	return resp, nil
}

func (d *dialogue) dispatch(ctx context.Context, p DialogueProvider, identity dialogueIdentity, limit int) agentservice.Delivery {
	fail := func(err error) agentservice.Delivery {
		return agentservice.Delivery{Silent: true, Error: err, LLMFailed: errors.Is(err, modelservice.ErrFailed)}
	}
	if err := d.live(); err != nil {
		return fail(err)
	}
	snapshot, target, err := d.models.ResolveForTurn(ctx, modelservice.WorkloadDialogue, d.route)
	if err != nil {
		return fail(err)
	}
	d.snapshot, d.model = snapshot, target.UpstreamModel
	if err := d.live(); err != nil {
		return fail(err)
	}
	d.toolCtx, d.catalog = p.Tools(ctx, d.in)
	d.results = make(map[string]bool)
	input := dialogueStep{dialogueIdentity: identity, Text: d.in.Text, Warning: d.in.Warning, Tools: []core.Tool{}}
	d.tools = make(map[string]core.Tool)
	for _, tool := range d.catalog.Tools() {
		if source, ok := d.catalog.Source(tool.Name); ok && source == toolruntime.Extension {
			d.tools[tool.Name] = tool
			input.Tools = append(input.Tools, tool)
		}
	}
	guest := context.WithValue(ctx, turnKey{}, &d.turn)
	review := agentservice.ReviewContext(ctx)
	for d.iteration = 0; d.iteration < limit; d.iteration++ {
		d.called, d.warning = false, input.Warning
		value, err := d.ext.CallService(guest, agentservice.Name, "dialogue", input)
		if d.modelErr != nil {
			return fail(d.modelErr)
		}
		if err != nil {
			return fail(err)
		}
		a, err := decodeAction(value)
		if err != nil {
			return fail(err)
		}
		if a.Silent {
			return agentservice.Delivery{Silent: true}
		}
		if a.Output != nil {
			text, blocked := d.in.ReviewReply(ctx, *a.Output)
			return agentservice.Delivery{Content: text, OutputBlocked: blocked}
		}
		results, warning, err := d.query(review, a.Query)
		if err != nil {
			return fail(err)
		}
		d.reviewedQuery(a.Query, results)
		input.Warning = warning
		input.Continuation = &continuation{State: a.State, Results: results}
	}
	return fail(agentservice.ErrMaxIterationsReached)
}
