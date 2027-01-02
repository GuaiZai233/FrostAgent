package modelservice

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// ForRun never selects a concrete plugin. The run must declare a dependency
// on model. A new turn may see a new provider; an old one must not switch.
func ForRun(run *pluginlife.Run) *Client {
	client := &Client{}
	client.run.Store(run)
	return client
}

type Client struct {
	run atomic.Pointer[pluginlife.Run]
}

func (c *Client) consumer() *pluginlife.Run {
	if c == nil {
		return nil
	}
	return c.run.Load()
}

type Snapshot struct {
	consumer *pluginlife.Run
	service  pluginlife.Service
	ticket   *ticket
	err      error
}

func (c *Client) Snapshot(ctx context.Context) *Snapshot {
	run := c.consumer()
	if run == nil {
		return &Snapshot{err: pluginlife.ErrRetired}
	}
	s := &Snapshot{consumer: run, service: run.ServiceByName(Name)}
	value, err := s.service.CallOperation(ctx, "snapshot", nil)
	s.err = err
	if err == nil {
		s.ticket, _ = value.(*ticket)
		if s.ticket == nil {
			s.err = pluginlife.ErrOperation
		}
	}
	return s
}

// SnapshotForTurn lets a canceled dialogue leave a slow native capture. The
// service still owns and drains that operation. A canceled snapshot is never
// replaced with a new generation by WithSnapshot.
func (c *Client) SnapshotForTurn(ctx context.Context) *Snapshot {
	if err := ctx.Err(); err != nil {
		return &Snapshot{err: err}
	}
	done := make(chan *Snapshot, 1)
	go func() { done <- c.Snapshot(ctx) }()
	select {
	case s := <-done:
		if ctx.Err() == nil {
			return s
		}
	case <-ctx.Done():
	}
	return &Snapshot{err: ctx.Err()}
}

// ProviderGeneration distinguishes repairs by replacement from catalog edits.
// It is local to the runtime and must not be persisted as model identity.
func (s *Snapshot) ProviderGeneration() uint64 {
	if s == nil || s.ticket == nil {
		return 0
	}
	return s.ticket.caller.ProviderGeneration
}

func (s *Snapshot) CatalogRevision() int64 {
	if s == nil || s.ticket == nil {
		return 0
	}
	return s.ticket.revision
}

// LoadError distinguishes an inconsistent storage read from an uninstalled or
// temporarily unavailable provider. Only the former is a storage fault.
func (s *Snapshot) LoadError() error {
	if s != nil && errors.Is(s.err, ErrStorage) {
		return ErrStorage
	}
	return nil
}

type snapshotKey struct{}

func (c *Client) WithSnapshot(ctx context.Context, s *Snapshot) context.Context {
	if s == nil {
		s = c.Snapshot(ctx)
	}
	return context.WithValue(ctx, snapshotKey{}, s)
}

func (c *Client) snapshot(ctx context.Context) *Snapshot {
	s, _ := ctx.Value(snapshotKey{}).(*Snapshot)
	if s == nil {
		return c.Snapshot(ctx)
	}
	if s.consumer == nil || s.consumer != c.consumer() {
		return &Snapshot{err: pluginlife.ErrRetired}
	}
	return s
}

func invoke[T any](ctx context.Context, s *Snapshot, operation string, input any) (T, error) {
	var zero T
	if s == nil {
		return zero, pluginlife.ErrRetired
	}
	if s.err != nil {
		return zero, s.err
	}
	value, err := s.service.CallOperation(ctx, operation, invocation{ticket: s.ticket, input: input})
	result, ok := value.(T)
	if err == nil && !ok {
		return zero, pluginlife.ErrOperation
	}
	return result, err
}

func (s *Snapshot) Resolve(ctx context.Context, workload Workload, scope Scope) (Target, error) {
	return invoke[Target](ctx, s, "resolve", selection{workload, scope})
}

type Provider struct {
	client   *Client
	workload Workload
	timeout  time.Duration
}

func (c *Client) Provider(w Workload, timeout time.Duration) *Provider {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Provider{client: c, workload: w, timeout: timeout}
}

type preparedChatKey struct{}

type preparedChat struct {
	snapshot       *Snapshot
	input          *core.ChatRequest // Private, validated copy. Nil for a native-only call.
	mu             sync.Mutex
	attempted      bool // Even an invalid forward makes wrapper admission provisional.
	used           bool // Only a valid forward can claim the reservation.
	closed         bool
	done           chan struct{} // Non-nil only once the model has been admitted.
	settlement     *Settlement   // Owned by the reservation, independent of adapter meters.
	forwardErr     error         // An attempted forward fails closed until the provider returns.
	check, confirm func(context.Context) error
}

func (s *Snapshot) Available() bool {
	return s != nil && s.err == nil && s.ticket != nil && s.service.Available()
}

// ResolveForTurn uses the pinned snapshot, or captures one for an unselected
// request. The caller can stop waiting for a slow native resolver. Only the
// service invocation outlives cancellation, never prompt handling or billing.
func (c *Client) ResolveForTurn(ctx context.Context, workload Workload, scope Scope) (*Snapshot, Target, error) {
	if err := ctx.Err(); err != nil {
		return nil, Target{}, err
	}
	type selectionResult struct {
		snapshot *Snapshot
		target   Target
		err      error
	}
	done := make(chan selectionResult, 1)
	go func() {
		s := c.snapshot(ctx)
		target, err := s.Resolve(ctx, workload, scope)
		done <- selectionResult{s, target, err}
	}()
	select {
	case result := <-done:
		if err := ctx.Err(); err != nil {
			return nil, Target{}, err
		}
		return result.snapshot, result.target, result.err
	case <-ctx.Done():
		return nil, Target{}, ctx.Err()
	}
}

// BindChat checks the selection before any external charge, including a
// non-refundable welcome grant. Only an unselected request can start a new
// snapshot. A wrapper still needs the original snapshot to forward a call.
func BindChat(ctx context.Context, provider core.LLMProvider, req *core.ChatRequest) (context.Context, func() bool, error) {
	s, _ := ctx.Value(snapshotKey{}).(*Snapshot)
	if s != nil && !s.Available() {
		if s.err != nil && s.service.Available() {
			return ctx, nil, s.err
		}
		return ctx, nil, pluginlife.ErrRetired
	}
	var input *core.ChatRequest
	if p, ok := provider.(*Provider); ok {
		if p == nil || !prepareChat(p.workload, req) {
			return ctx, nil, pluginlife.ErrOperation
		}
		if s == nil && req.Model != "" {
			return ctx, nil, pluginlife.ErrRetired
		}
		capture, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		selected, target, err := p.client.ResolveForTurn(capture, p.workload, Scope(req.Route))
		if err != nil {
			return ctx, nil, err
		}
		if req.Model != "" && req.Model != target.UpstreamModel {
			return ctx, nil, pluginlife.ErrRetired
		}
		s, req.Model = selected, target.UpstreamModel
		ctx = p.client.WithSnapshot(ctx, s)
		input = copyChatInput(*req)
	} else if s != nil {
		// A native provider can accept data outside the public contract. It
		// can only forward a request that already satisfied that contract.
		original := *req
		if prepareChatData(&original) {
			input = copyChatInput(original)
		}
	}
	bound := &preparedChat{snapshot: s, input: input}
	ctx = context.WithValue(ctx, preparedChatKey{}, bound)
	if s == nil {
		return ctx, nil, nil
	}
	return ctx, s.Available, nil
}

// WithChatAdmission scopes forwarding to one provider invocation after BindChat.
// The worker must close it even on panic. Closing rejects outstanding lookups,
// waits for an admitted model to record usage and reports the outcome of the
// forward. A wrapper cannot turn a failed or unfinished forward into success.
func WithChatAdmission(ctx context.Context, settlement *Settlement, check, confirm func(context.Context) error) (context.Context, func() (bool, error), error) {
	bound, _ := ctx.Value(preparedChatKey{}).(*preparedChat)
	if bound == nil || settlement == nil || check == nil || confirm == nil {
		return nil, nil, pluginlife.ErrOperation
	}
	bound.mu.Lock()
	if bound.check != nil {
		bound.mu.Unlock()
		return nil, nil, pluginlife.ErrRetired
	}
	bound.check, bound.confirm, bound.settlement = check, confirm, settlement
	bound.mu.Unlock()
	call, cancel := context.WithCancel(ctx)
	return call, func() (bool, error) {
		bound.mu.Lock()
		bound.closed = true
		done, attempted, err := bound.done, bound.attempted, bound.forwardErr
		bound.mu.Unlock()
		cancel()
		if done != nil {
			<-done
		}
		return attempted, err
	}, nil
}

func (b *preparedChat) claim(s *Snapshot, consumer *pluginlife.Run, req *core.ChatRequest) bool {
	// Mark the attempt before validation, which can outlive an adapter that
	// returns early. Do not run any data conversion under the admission lock.
	b.mu.Lock()
	if b.closed || b.used || b.check == nil {
		b.mu.Unlock()
		return false
	}
	b.attempted, b.forwardErr = true, pluginlife.ErrRetired
	b.mu.Unlock()
	input := b.input
	if s == nil || s != b.snapshot || s.consumer == nil || s.consumer != consumer || input == nil ||
		req.Model != input.Model || req.Route != input.Route || req.BoundedOutput != input.BoundedOutput ||
		req.MaxTokens != input.MaxTokens || !prepareChatData(req) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.used || !reflect.DeepEqual(req.Messages, input.Messages) || !reflect.DeepEqual(req.Tools, input.Tools) {
		return false
	}
	// Use the private copy even if a wrapper edits its input during resolve.
	req.Messages, req.Tools = input.Messages, input.Tools
	b.used = true
	return true
}

func (b *preparedChat) admit(ctx context.Context) (func(), error) {
	// A slow access lookup must not hold the reservation open after the
	// wrapper exits. Only the final checkpoint confirmation runs under mu.
	if err := b.check(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.done != nil {
		return nil, pluginlife.ErrRetired
	}
	if err := b.confirm(ctx); err != nil {
		return nil, err
	}
	b.done = make(chan struct{})
	return func() { close(b.done) }, nil
}

func (p *Provider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return p.invokeChat(ctx, req, nil)
}

func (p *Provider) invokeChat(ctx context.Context, req core.ChatRequest, sink *streamSink) (out *core.ChatResponse, err error) {
	var s *Snapshot
	var target *Target
	bound, _ := ctx.Value(preparedChatKey{}).(*preparedChat)
	if bound == nil {
		s = p.client.snapshot(ctx)
	} else {
		s, _ = ctx.Value(snapshotKey{}).(*Snapshot)
		if !bound.claim(s, p.client.consumer(), &req) {
			return nil, pluginlife.ErrRetired
		}
		// Only the winning claim can publish its result. Invalid retries and
		// late calls must not overwrite it. A panic leaves the default failure.
		defer func() {
			if err != nil || out != nil {
				bound.mu.Lock()
				bound.forwardErr = err
				bound.mu.Unlock()
			}
		}()
		// A wrapper can hide the effective workload until it forwards.
		selected, actual, err := p.client.ResolveForTurn(ctx, p.workload, Scope(req.Route))
		if err != nil {
			return nil, err
		}
		if selected != s || actual.UpstreamModel != req.Model {
			return nil, pluginlife.ErrRetired
		}
		target = &actual
	}
	operation := "chat"
	if sink != nil {
		operation = "stream"
		sink.service = s.service
	}
	settlement, _ := ctx.Value(settlementKey{}).(*Settlement)
	out, err = invoke[*core.ChatResponse](ctx, s, operation, chat{
		workload: p.workload, request: req, timeout: p.timeout, sink: sink, settlement: settlement, bound: bound, target: target,
	})
	if sink != nil && sink.err != nil && (err == nil || !errors.Is(err, pluginlife.ErrRetired) && ctx.Err() == nil) {
		return nil, sink.err
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Stream does not publish to an IM adapter or authorize executing a tool.
// The serialized sink must use the supplied context for blocking work: it
// ends with the call, the consumer or the provider, whichever comes first.
func (p *Provider) Stream(ctx context.Context, req core.ChatRequest, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if emit == nil {
		if bound, ok := ctx.Value(preparedChatKey{}).(*preparedChat); ok {
			bound.mu.Lock()
			if !bound.used && !bound.closed {
				bound.attempted, bound.forwardErr = true, pluginlife.ErrOperation
			}
			bound.mu.Unlock()
		}
		return nil, pluginlife.ErrOperation
	}
	// A transport timeout alone cannot unblock an automatic snapshot read
	// or a synchronous callback. All three share the request deadline.
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	sink := &streamSink{parent: ctx, emit: emit}
	return p.invokeChat(ctx, req, sink)
}

type streamSink struct {
	parent  context.Context
	service pluginlife.Service
	emit    func(context.Context, string) error
	err     error
}

var errSinkStopped = errors.New("model stream sink stopped")

// bind is called inside CallOperation. Only cancellation crosses back into the
// consumer; its private callback error is never handed to the provider.
func (s *streamSink) bind(call context.Context) (func(context.Context, string) error, func()) {
	deadline, _ := call.Deadline() // Stream always supplies a request deadline.
	ctx, cancel := context.WithDeadline(s.parent, deadline)
	stop := context.AfterFunc(call, func() {
		// Let the shared deadline expire as DeadlineExceeded, not Canceled.
		if call.Err() != context.DeadlineExceeded {
			cancel()
		}
	})
	var mu sync.Mutex
	closed := false
	yield := func(live context.Context, text string) (err error) {
		mu.Lock()
		defer mu.Unlock()
		if closed || !s.service.Available() {
			return pluginlife.ErrRetired
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.err != nil {
			return errSinkStopped
		}
		defer func() {
			if recover() != nil {
				s.err = errors.New("model stream sink panicked")
				err = errSinkStopped
			}
		}()
		if live == nil {
			return pluginlife.ErrOperation
		}
		// Keep the consumer's values and carry only the provider's cancellation,
		// deadline and recursion markers. A VM capability can expire or be
		// revoked well before the enclosing model request ends.
		until, ok := live.Deadline()
		if !ok || deadline.Before(until) {
			until = deadline
		}
		callback, finish := context.WithDeadline(ctx, until)
		defer finish()
		unlink := context.AfterFunc(live, func() {
			if live.Err() != context.DeadlineExceeded {
				finish()
			}
		})
		defer unlink()
		if err := live.Err(); err != nil {
			return err
		}
		if s.err = s.emit(pluginlife.CarryCallPathMarkers(callback, live), text); s.err != nil {
			return errSinkStopped
		}
		return callback.Err()
	}
	closeSink := func() {
		stop()
		cancel()
		mu.Lock()
		closed = true
		mu.Unlock()
	}
	return yield, closeSink
}

// EmbeddingSession pins the selection and vector space across multiple batches.
func (c *Client) EmbeddingSession(ctx context.Context, scope Scope) (Target, core.EmbeddingProvider, error) {
	s := c.snapshot(ctx)
	target, err := s.Resolve(ctx, WorkloadEmbedding, scope)
	if err != nil {
		return Target{}, nil, err
	}
	if target.EmbeddingFingerprint == "" {
		return Target{}, nil, pluginlife.ErrOperation
	}
	return target, &embedding{snapshot: s, route: core.RouteContext(scope), model: target.UpstreamModel}, nil
}

type embedding struct {
	snapshot *Snapshot
	route    core.RouteContext
	model    string
}

func (e *embedding) Embed(ctx context.Context, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	req.Route, req.Model = e.route, e.model
	return invoke[*core.EmbeddingResponse](ctx, e.snapshot, "embed", req)
}
