package agentservice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// DefaultMaxIterations is the instance fallback for ordinary agent turns.
const DefaultMaxIterations = 35

// ErrMaxIterationsReached distinguishes an exhausted turn from a model failure.
var ErrMaxIterationsReached = errors.New("达到最大迭代次数，未能得出最终答案")

// DialogueInput is one direct user message from a trusted Go adapter. It is
// not a transcript, a model request or a guest-supplied identity. SessionID
// is the adapter's existing key, not permission to import another agent's data.
type DialogueInput struct {
	SessionID string
	Actor     security.Principal
	Scope     modelservice.Scope
	Text      string
	Billing   *BillingRunState `json:"-"`
}

// DialogueTurn is for trusted bindings only. The handler reviews complete
// candidates in its loop, before deciding whether to retry or remain silent.
// Neither the handler nor a guest gets the consumer's output callback.
type DialogueTurn struct {
	DialogueInput
	Warning     string
	Live        func() error                                 `json:"-"`
	ReviewReply func(context.Context, string) (string, bool) `json:"-"`
}

type DialogueHandler func(context.Context, DialogueTurn) Delivery

type dialogueRequest struct {
	service   pluginlife.Service
	parentErr func() error
	input     DialogueInput
	emit      ReplySink
	used      atomic.Bool
	usage     core.Usage
}

type dialogueReply struct{ delivery Delivery }

func (r *dialogueRequest) failure(err error) Delivery {
	return Delivery{Silent: true, Error: err, Usage: r.usage}
}

// Dialogue returns the aggregate even when emit is present. Accepting a chunk
// is not a delivery ACK. On transport failure only completed usage survives.
func (c *Client) Dialogue(ctx context.Context, in DialogueInput, emit ReplySink) Delivery {
	r := &dialogueRequest{}
	// Validate before canonicalization can turn malformed input into a different identity.
	if c == nil || ctx == nil || !utf8.ValidString(in.Actor.Platform) || strings.TrimSpace(in.Actor.Platform) == "" ||
		!utf8.ValidString(in.Actor.UserID) || !utf8.ValidString(in.Scope.Platform) || !utf8.ValidString(in.Scope.GroupID) ||
		!utf8.ValidString(in.SessionID) || strings.TrimSpace(in.SessionID) == "" ||
		!utf8.ValidString(in.Text) || strings.TrimSpace(in.Text) == "" {
		return r.failure(pluginlife.ErrOperation)
	}
	actor, err := security.NewPrincipal(in.Actor.Platform, in.Actor.UserID)
	if err != nil {
		return r.failure(pluginlife.ErrOperation)
	}
	if b := in.Billing; b != nil && (!b.BillingActive || b.Platform != actor.Platform || b.ExternalID != actor.UserID || strings.TrimSpace(b.TaskID) == "") {
		return r.failure(pluginlife.ErrOperation)
	}
	run := c.run.Load()
	if run == nil {
		return r.failure(pluginlife.ErrRetired)
	}
	in.Actor = actor
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	r.service, r.parentErr, r.input, r.emit = run.ServiceByName(Name), parent.Err, in, emit
	v, err := r.service.CallOperation(parent, "dialogue", r)
	if err != nil {
		return r.failure(err)
	}
	reply, ok := v.(dialogueReply)
	if !ok || !r.used.Load() {
		return r.failure(pluginlife.ErrOperation)
	}
	return reply.delivery
}

// ProvideDialogue publishes both operations in one generation. Scheduled is
// optional: a dialogue provider must not silently inherit another agent's jobs.
// valid checks the binding's original dependencies through the last handoff.
// Providers without dependencies can pass run.Active.
func ProvideDialogue(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, handle DialogueHandler, scheduled PrepareScheduled, valid func() bool) error {
	var prepare GuardedPrepare
	if scheduled != nil {
		prepare = scheduled.guarded()
	}
	return provideDialogue(run, instance, controller, logger, handle, prepare, valid, nil)
}

// ProvideGuardedDialogue binds both operations to one provider grant. The
// adapter must check ownership when binding. valid must check both the grant
// and the original dependencies through review and the last output callback.
func ProvideGuardedDialogue(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, handle DialogueHandler, scheduled GuardedPrepare, valid func() bool, revoked <-chan struct{}) error {
	if valid == nil || revoked == nil {
		return pluginlife.ErrOperation
	}
	// Don't wait for the cancellation goroutine to see a closed signal.
	active := func() bool {
		if !valid() {
			return false
		}
		select {
		case <-revoked:
			return false
		default:
			return true
		}
	}
	return provideDialogue(run, instance, controller, logger, handle, scheduled, active, revoked)
}

func provideDialogue(run *pluginlife.Run, instance string, controller *security.Controller, logger *logs.Store, handle DialogueHandler, scheduled GuardedPrepare, valid func() bool, revoked <-chan struct{}) error {
	if run == nil || strings.TrimSpace(instance) == "" || controller == nil || handle == nil || valid == nil {
		return pluginlife.ErrOperation
	}
	ops := map[string]pluginlife.Handler{
		"dialogue": func(ctx context.Context, value any) (any, error) {
			r, ok := value.(*dialogueRequest)
			if !ok || r == nil {
				return nil, pluginlife.ErrOperation
			}
			if !r.service.MatchesCall(ctx, run) || !r.used.CompareAndSwap(false, true) {
				return nil, pluginlife.ErrRetired
			}
			if revoked != nil {
				call, cancel := watchRevocation(ctx, revoked)
				defer cancel()
				ctx = call
			}
			gate := NewGate(controller, logger, r.input.Actor, instance, r.input.SessionID, false)
			out := r.invoke(ctx, gate, handle, valid)
			return dialogueReply{out}, nil
		},
	}
	if scheduled != nil {
		ops["scheduled"] = scheduledOperation(run, instance, controller, logger, scheduled, valid, revoked)
	}
	return run.ProvideService(Name, ops)
}

// Keep the service's cancellation and recursion markers, never its caller
// identity or a provider's private context values, on callbacks and reviews.
type dialogueLifetime struct{ context.Context }

func (dialogueLifetime) Value(any) any { return nil }

// ReviewContext preserves deadlines, cancellation and recursion markers, but
// strips service caller identity, tool authority and provider-private state.
func ReviewContext(ctx context.Context) context.Context {
	return pluginlife.CarryCallPathMarkers(dialogueLifetime{ctx}, ctx)
}

func (r *dialogueRequest) invoke(ctx context.Context, gate Gate, handle DialogueHandler, valid func() bool) Delivery {
	service, parentErr := r.service, r.parentErr
	live := func() error {
		if !valid() || !service.Available() {
			return pluginlife.ErrRetired
		}
		if err := parentErr(); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := live(); err != nil {
		return r.failure(err)
	}
	private := ReviewContext(ctx)
	in := r.input
	d := gate.Evaluate(private, security.StageIngress, security.SourceUserDirect, in.Text, "")
	if err := live(); err != nil {
		return r.failure(err)
	}
	if security.Blocks(d.Action) || d.Action == security.WatchdogFilter && d.SanitizedContent == "" {
		return Delivery{Silent: true, OutputBlocked: true}
	}
	if d.Action == security.WatchdogFilter {
		in.Text = d.SanitizedContent
	}
	turn := DialogueTurn{DialogueInput: in, Warning: d.WarningNotice, Live: live}
	out := turn.run(ctx, private, gate, handle)
	r.usage = out.Usage
	if err := live(); err != nil {
		return r.failure(err)
	}
	if out.Content == "" || out.OutputBlocked {
		return out
	}
	check := func() error {
		if err := live(); err != nil {
			return err
		}
		if err := gate.CheckAccess(private); err != nil {
			return err
		}
		return live()
	}
	if r.emit == nil || strings.TrimSpace(out.Content) == "" {
		if err := check(); err != nil {
			return r.failure(err)
		}
	} else if err := r.emit.WriteReviewed(private, out.Content, check); err != nil {
		return r.failure(err)
	}
	return out
}

// Certification belongs to exactly one invocation. The binding remembers only
// the last reviewed replacement, never the original draft. It closes and drains
// review before streaming, even if an adapter panics or retains the callback.
func (t DialogueTurn) run(ctx, private context.Context, gate Gate, handle DialogueHandler) (out Delivery) {
	call, cancel := context.WithCancel(private)
	live := t.Live
	t.Live = func() error {
		if err := live(); err != nil {
			return err
		}
		return call.Err()
	}
	var mu sync.Mutex
	var reviewed string
	var blocked bool
	defer func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case out.Silent || out.Banned || out.Error != nil:
			out.Content = ""
		case out.OutputBlocked:
			// A separate denial (e.g. after billing) need not have a draft.
			if !blocked || out.Content != reviewed {
				out.Content = ""
			}
		case blocked || reviewed != out.Content || !utf8.ValidString(out.Content):
			out = Delivery{Silent: true, Error: pluginlife.ErrOperation, Usage: out.Usage}
		case strings.TrimSpace(out.Content) == agent.AssistantSilentMarker:
			out.Silent, out.Content = true, ""
		}
		reviewed = ""
	}()
	t.ReviewReply = func(parent context.Context, text string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if blocked || parent == nil || parent.Err() != nil || t.Live() != nil || !utf8.ValidString(text) {
			reviewed, blocked = "", true
			return reviewed, blocked
		}
		review, stop := context.WithCancel(call)
		defer stop()
		unlink := context.AfterFunc(parent, stop)
		defer unlink()
		reviewed, blocked = "", true
		reviewed, blocked = gate.ReviewReply(review, text)
		if parent.Err() != nil || t.Live() != nil {
			reviewed, blocked = "", true
		}
		return reviewed, blocked
	}
	return handle(ctx, t)
}
