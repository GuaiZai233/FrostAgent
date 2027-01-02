package agentservice

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

const (
	Name       = "agent"
	ConsumerID = "agent-consumers"
)

// Client follows the dependency of a single plugin run. Only LegacyConsumer
// updates its binding between requests from instance-owned adapters.
type Client struct {
	run atomic.Pointer[pluginlife.Run]
}

func ForRun(run *pluginlife.Run) *Client {
	c := &Client{}
	c.run.Store(run)
	return c
}

func LegacyConsumer(version string, client *Client) pluginlife.Definition {
	return pluginlife.Definition{
		ID: ConsumerID, Version: version, Source: pluginlife.Native,
		RequiresServices: []string{Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if client == nil {
				return pluginlife.ErrOperation
			}
			if err := run.Own(func() error {
				client.run.CompareAndSwap(run, nil)
				return nil
			}); err != nil {
				return err
			}
			return run.Stage(func(context.Context, *pluginlife.Run) error {
				client.run.Store(run)
				return nil
			}, nil)
		},
	}
}

// Both envelopes are private. A JSON service can neither manufacture a task
// grant nor return an unreviewed draft as a completed operation.
type scheduledRequest struct {
	service   pluginlife.Service
	parentErr func() error
	input     ScheduledInput
	used      atomic.Bool
	model     string
	usage     int
}

type scheduledReply struct {
	output string
	silent bool
}

// Check the original sources synchronously too: cancellation of the detached
// service context propagates asynchronously.
func (r *scheduledRequest) live() error {
	if !r.service.Available() {
		return pluginlife.ErrRetired
	}
	return r.parentErr()
}

func (c *Client) RunScheduledAgent(ctx context.Context, in ScheduledInput) (ScheduledResult, error) {
	if c == nil || ctx == nil || strings.TrimSpace(in.TaskID) == "" {
		return ScheduledResult{}, pluginlife.ErrOperation
	}
	run := c.run.Load()
	if run == nil {
		return ScheduledResult{}, pluginlife.ErrRetired
	}
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	req := &scheduledRequest{service: run.ServiceByName(Name), parentErr: parent.Err, input: in}
	value, err := req.service.CallOperation(parent, "scheduled", req)
	// Only accounting survives a failure or a generation ending. Never recover
	// output or a silent decision that CallOperation discarded.
	result := ScheduledResult{Usage: req.usage, Model: req.model}
	if err != nil {
		return result, err
	}
	reply, ok := value.(scheduledReply)
	if !ok || !req.used.Load() {
		return result, pluginlife.ErrOperation
	}
	result.Output, result.Silent = reply.output, reply.silent
	return result, nil
}

// Provide is the trusted Go binding, not the implementation of the agent.
// It owns review and connector grants even when the handler is replaced.
func Provide(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, prepare PrepareScheduled) error {
	if prepare == nil {
		return pluginlife.ErrOperation
	}
	return ProvideGuarded(run, instance, controller, logger, prepare.guarded(), func() bool { return true }, nil)
}

func (prepare PrepareScheduled) guarded() GuardedPrepare {
	return func(ctx context.Context, scope modelservice.Scope, _ func() error) (string, ScheduledHandler, error) {
		return prepare(ctx, scope)
	}
}

// A guarded binding also checks the original request before nested calls.
// The provider and VM each have detached, asynchronously canceled contexts.
type GuardedPrepare func(context.Context, modelservice.Scope, func() error) (string, ScheduledHandler, error)

// ProvideGuarded additionally bounds calls by a revocable provider grant.
func ProvideGuarded(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, prepare GuardedPrepare, valid func() bool, revoked <-chan struct{}) error {
	if run == nil || strings.TrimSpace(instance) == "" || controller == nil || prepare == nil || valid == nil {
		return pluginlife.ErrOperation
	}
	return run.ProvideService(Name, map[string]pluginlife.Handler{
		"scheduled": scheduledOperation(run, instance, controller, logger, prepare, valid, revoked),
	})
}

// Revocation can occur without retiring the provider. Wake blocked work as
// well as checking the original grant synchronously at admission boundaries.
func watchRevocation(ctx context.Context, revoked <-chan struct{}) (context.Context, context.CancelFunc) {
	call, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-call.Done():
		case <-revoked:
			cancel()
		}
	}()
	return call, func() {
		cancel()
		<-done
	}
}

func scheduledOperation(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, prepare GuardedPrepare, valid func() bool, revoked <-chan struct{}) pluginlife.Handler {
	return func(ctx context.Context, value any) (any, error) {
		req, ok := value.(*scheduledRequest)
		if !ok || req == nil {
			return nil, pluginlife.ErrOperation
		}
		if !req.service.MatchesCall(ctx, run) || !req.used.CompareAndSwap(false, true) {
			return nil, pluginlife.ErrRetired
		}
		live := func() error {
			if !valid() {
				return pluginlife.ErrRetired
			}
			return req.live()
		}
		if err := live(); err != nil {
			return nil, err
		}
		if revoked != nil {
			call, cancel := watchRevocation(ctx, revoked)
			defer cancel()
			ctx = call
		}
		model, handle, err := prepare(ctx, req.input.Scope, live)
		req.model = model
		if err != nil {
			return nil, err
		}
		// Restored tasks keep their IDs but must not share an access record.
		actor := security.Principal{Platform: "system", UserID: instance + "/" + req.input.TaskID}
		gate := NewGate(controller, logger, actor, instance, "", req.input.Preview)
		out, err := runScheduled(ctx, req.input, &gate, model, handle, live)
		req.usage = out.Usage
		return scheduledReply{out.Output, out.Silent}, err
	}
}
