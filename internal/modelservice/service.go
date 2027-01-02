package modelservice

import (
	"context"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// A ticket is a native, opaque reference. No public operation accepts a caller-
// supplied provider, endpoint, revision number or serialized session. The run
// pointer distinguishes instances even when both generation counters match.
type ticket struct {
	owner    *pluginlife.Run
	caller   pluginlife.ServiceCaller
	session  Session
	revision int64
}

type selection struct {
	workload Workload
	scope    Scope
}

type resolvedChatKey struct{}

// ResolvedChatTarget is available only inside the current provider operation.
// A guest adapter can reuse the verified selection without another VM call
// between final admission and forwarding the request.
func ResolvedChatTarget(ctx context.Context) (Target, bool) {
	target, ok := ctx.Value(resolvedChatKey{}).(Target)
	return target, ok
}

type chat struct {
	target     *Target
	workload   Workload
	request    core.ChatRequest
	timeout    time.Duration
	sink       *streamSink
	settlement *Settlement
	bound      *preparedChat
}

type invocation struct {
	ticket *ticket
	input  any
}

func operation[T, R any](run *pluginlife.Run, call func(context.Context, Session, T) (R, error)) pluginlife.Handler {
	return func(ctx context.Context, value any) (any, error) {
		inv, ok := value.(invocation)
		if !ok || inv.ticket == nil {
			return nil, pluginlife.ErrOperation
		}
		caller, ok := pluginlife.ServiceCallerFromContext(ctx)
		if !ok || inv.ticket.owner != run || inv.ticket.caller != caller {
			return nil, pluginlife.ErrRetired
		}
		input, ok := inv.input.(T)
		if !ok {
			return nil, pluginlife.ErrOperation
		}
		return call(ctx, inv.ticket.session, input)
	}
}

// Provide binds all operations together. Even a captured view cannot execute
// anything outside CallOperation's cancellation, drain and late-result checks.
func Provide(run *pluginlife.Run, capture func(context.Context) (Session, error)) error {
	if run == nil || capture == nil {
		return pluginlife.ErrOperation
	}
	chatOperation := func(stream bool) pluginlife.Handler {
		return operation(run, func(ctx context.Context, s Session, c chat) (*core.ChatResponse, error) {
			if stream != (c.sink != nil) || c.workload == "" || c.workload == WorkloadEmbedding || !prepareChatData(&c.request) {
				return nil, pluginlife.ErrOperation
			}
			var emit func(context.Context, string) error
			if stream {
				var closeSink func()
				emit, closeSink = c.sink.bind(ctx)
				defer closeSink()
			}
			if c.target != nil {
				ctx = context.WithValue(ctx, resolvedChatKey{}, *c.target)
			}
			// Check access after route resolution and request validation, while
			// both generations are pinned and can cancel a blocked check.
			if c.bound != nil {
				finish, err := c.bound.admit(ctx)
				if err != nil {
					return nil, err
				}
				defer finish()
			}
			out, err := s.Chat(ctx, c.workload, c.request, c.timeout, emit)
			if err != nil {
				return nil, publicError(err)
			}
			if out == nil {
				return nil, pluginlife.ErrOperation
			}
			// Record only a completed request, before CallOperation rejects late data.
			if c.bound != nil {
				c.bound.settlement.record(out.Usage)
			}
			c.settlement.record(out.Usage)
			return out, nil
		})
	}
	return run.ProvideService(Name, map[string]pluginlife.Handler{
		"snapshot": func(ctx context.Context, input any) (any, error) {
			caller, ok := pluginlife.ServiceCallerFromContext(ctx)
			if !ok || input != nil {
				return nil, pluginlife.ErrOperation
			}
			session, err := capture(ctx)
			if err != nil {
				return nil, publicError(err)
			}
			if session == nil {
				return nil, pluginlife.ErrOperation
			}
			return &ticket{owner: run, caller: caller, session: session, revision: session.CatalogRevision()}, nil
		},
		"resolve": operation(run, func(ctx context.Context, s Session, q selection) (Target, error) {
			target, err := s.Resolve(ctx, q.workload, q.scope)
			if err != nil {
				return Target{Mode: target.Mode}, publicError(err)
			}
			return target, nil
		}),
		"chat":   chatOperation(false),
		"stream": chatOperation(true),
		"embed": operation(run, func(ctx context.Context, s Session, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
			out, err := s.Embed(ctx, req)
			if err != nil {
				return nil, publicError(err)
			}
			if out == nil || len(out.Vectors) == 0 || len(out.Vectors) != len(req.Input) {
				return nil, pluginlife.ErrOperation
			}
			return out, nil
		}),
	})
}
