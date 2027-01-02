package llm

import (
	"context"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const AgentPluginID = "agent"

// Each activation owns its engine and model dependency. The shared tool
// registry keeps its own registrations and access policies across activations.
type AgentPlugin struct {
	Scope         *runtimescope.Scope
	Security      *security.Controller
	BillingClient *billing.Client
	Tools         *toolruntime.Registry
}

// InitAgentRuntime reads the instance limits and binds workloads to the model
// consumer already owned by this engine. Call only during construction, before
// publication. The temporary legacy assembly shares this initialization.
func (e *Engine) InitAgentRuntime() {
	e.MaxIterations = e.Scope.PositiveInt("AGENT_MAX_ITERATIONS", DefaultMaxIterations)
	e.SubagentMaxIterations = e.Scope.PositiveInt("SUBAGENT_MAX_ITERATIONS", 0)
	e.SubagentRunTimeout = e.Scope.PositiveDuration("SUBAGENT_RUN_TIMEOUT", DefaultSubagentRunTimeout)
	e.ModelName = modelservice.Name
	e.Provider = e.Models.Dialogue(120 * time.Second)
	e.SubagentProvider = e.Models.Subagent()
	e.VisionProvider = e.Models.Vision()
	e.MediaProvider = e.Models.Media()
}

func (p AgentPlugin) newEngine(run *pluginlife.Run) (*Engine, error) {
	engine := &Engine{
		agentRun: run, Scope: p.Scope, InstanceID: p.Scope.InstanceID(), Security: p.Security,
		Models: modelservice.ForRun(run), BillingClient: p.BillingClient, BillingConfig: billing.LoadConfig(p.Scope.Getenv),
	}
	if p.Tools != nil {
		if err := p.Tools.BindInstance(engine.InstanceID); err != nil {
			return nil, err
		}
		engine.toolRegistry = p.Tools
	}
	engine.InitAgentRuntime()
	if err := run.Own(func() error {
		engine.sandboxSessions.cancelReleases()
		return nil
	}); err != nil {
		return nil, err
	}
	return engine, nil
}

// dialogue accepts one direct text input. The adapter cannot inject a system
// message, a model snapshot, a checkpoint or a platform send hook. Only the
// service can stream the result, after the existing loop finishes settlement.
func (e *Engine) dialogue(ctx context.Context, turn agentservice.DialogueTurn) agentservice.Delivery {
	if e.BillingConfig.Enabled != (turn.Billing != nil) || e.BillingConfig.Enabled && e.BillingClient == nil {
		return agentservice.Delivery{Silent: true, Error: pluginlife.ErrOperation}
	}
	run := RunContext{
		dialogue: &turn, Context: ctx, SessionID: turn.SessionID, InstanceID: e.InstanceID,
		ActorPlatform: turn.Actor.Platform, ActorUserID: turn.Actor.UserID, IncomingUserMessage: true,
		RouteScope: turn.Scope, SecurityNotice: turn.Warning, Billing: turn.Billing,
	}
	return e.RunForDelivery([]ChatMessage{{Role: "user", Content: turn.Text}}, run, NewTransientReplyLog())
}

type agentLifetimeKey struct{}

// enterAgent keeps caller values and deadlines. The original generation signal
// also lets runCanceled reject late results before the AfterFunc has run.
func (e *Engine) enterAgent(parent context.Context) (context.Context, func(), bool) {
	if e.agentRun == nil {
		return parent, func() {}, true
	}
	done, ok := e.agentRun.Enter()
	if !ok {
		return nil, nil, false
	}
	lifetime := e.agentRun.Context()
	ctx, cancel := context.WithCancel(context.WithValue(parent, agentLifetimeKey{}, lifetime))
	stop := context.AfterFunc(lifetime, cancel)
	leave := func() {
		stop()
		cancel()
		done()
	}
	if !e.agentRun.Active() {
		leave()
		return nil, nil, false
	}
	return ctx, leave, true
}

// Background work belongs to both the instance and the generation. It must
// not inherit the initiating turn's cancellation or request-local values.
func (e *Engine) enterBackground() (context.Context, func(), bool) {
	done, ok := e.Scope.Enter()
	if !ok {
		return nil, nil, false
	}
	ctx, leave, ok := e.enterAgent(e.Context())
	if !ok {
		done()
		return nil, nil, false
	}
	return ctx, func() { leave(); done() }, true
}

func (p AgentPlugin) Definition(version string) pluginlife.Definition {
	return pluginlife.Definition{
		ID: AgentPluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{agentservice.Name}, RequiresServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if p.Scope == nil || p.Scope.Lifetime().Err() != nil || p.Security == nil {
				return pluginlife.ErrOperation
			}
			engine, err := p.newEngine(run)
			if err != nil {
				return err
			}
			// A required provider retires before the graph detaches its consumers.
			// Keep checking this generation even after the engine returns.
			model := run.ServiceByName(modelservice.Name)
			return agentservice.ProvideDialogue(run, engine.InstanceID, engine.Security, engine.Log(), engine.dialogue, engine.prepareScheduled, model.Available)
		},
	}
}
