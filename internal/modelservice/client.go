package modelservice

import (
	"context"
	"errors"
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

// PinSnapshot captures the current model generation across work outside Chat,
// e.g. a billing reservation before the call and its settlement afterwards.
// Keep explicit snapshots (including stale ones) even for wrapped providers.
// A standalone provider without a service snapshot has no generation to check.
func PinSnapshot(ctx context.Context, provider core.LLMProvider) (context.Context, func() bool) {
	s, _ := ctx.Value(snapshotKey{}).(*Snapshot)
	if p, ok := provider.(*Provider); ok && p != nil && s == nil {
		capture, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		s = p.client.Snapshot(capture)
		ctx = p.client.WithSnapshot(ctx, s)
	}
	if s == nil {
		return ctx, nil
	}
	return ctx, s.service.Available
}

func (p *Provider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	settlement, _ := ctx.Value(settlementKey{}).(*Settlement)
	return invoke[*core.ChatResponse](ctx, p.client.snapshot(ctx), "chat", chat{
		workload: p.workload, request: req, timeout: p.timeout, settlement: settlement,
	})
}

// Stream does not publish to an IM adapter or authorize executing a tool.
// The serialized sink must use the supplied context for blocking work: it
// ends with the call, the consumer or the provider, whichever comes first.
func (p *Provider) Stream(ctx context.Context, req core.ChatRequest, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if emit == nil {
		return nil, pluginlife.ErrOperation
	}
	// A transport timeout alone cannot unblock an automatic snapshot read
	// or a synchronous callback. All three share the request deadline.
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	s := p.client.snapshot(ctx)
	sink := &streamSink{parent: ctx, service: s.service, emit: emit}
	result, err := invoke[*core.ChatResponse](ctx, s, "stream", chat{workload: p.workload, request: req, timeout: p.timeout, sink: sink})
	if err != nil && (errors.Is(err, pluginlife.ErrRetired) || ctx.Err() != nil) {
		return nil, err
	}
	if sink.err != nil {
		return nil, sink.err
	}
	if err != nil {
		return nil, err
	}
	return result, nil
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
