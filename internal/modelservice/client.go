package modelservice

import (
	"context"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// ForRun never selects a concrete plugin. The run must declare a dependency
// on model. A new turn may see a new provider; an old one must not switch.
func ForRun(run *pluginlife.Run) *Client { return &Client{run: run} }

type Client struct{ run *pluginlife.Run }

type Snapshot struct {
	client  *Client
	service pluginlife.Service
	ticket  *ticket
	err     error
}

func (c *Client) Snapshot(ctx context.Context) *Snapshot {
	s := &Snapshot{client: c}
	if c == nil || c.run == nil {
		s.err = pluginlife.ErrRetired
		return s
	}
	s.service = c.run.ServiceByName(Name)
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

func (s *Snapshot) CatalogRevision() int64 {
	if s == nil || s.ticket == nil {
		return 0
	}
	return s.ticket.revision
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
	if s.client != c {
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
	return &Provider{client: c, workload: w, timeout: timeout}
}

func (p *Provider) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	return invoke[*core.ChatResponse](ctx, p.client.snapshot(ctx), "chat", chat{workload: p.workload, request: req, timeout: p.timeout})
}

// Stream does not publish to an IM adapter or authorize executing a tool.
// The sink is call-scoped, serialized, and applies backpressure to the producer.
func (p *Provider) Stream(ctx context.Context, req core.ChatRequest, emit func(string) error) (*core.ChatResponse, error) {
	if emit == nil {
		return nil, pluginlife.ErrOperation
	}
	s := p.client.snapshot(ctx)
	var mu sync.Mutex
	var stopped error
	yield := func(text string) error {
		mu.Lock()
		defer mu.Unlock()
		if stopped != nil {
			return stopped
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.service.Available() {
			return pluginlife.ErrRetired
		}
		stopped = emit(text)
		return stopped
	}
	result, err := invoke[*core.ChatResponse](ctx, s, "stream", chat{p.workload, req, p.timeout, yield})
	mu.Lock()
	defer mu.Unlock()
	if err == nil && stopped != nil {
		result, err = nil, stopped
	}
	stopped = pluginlife.ErrRetired
	return result, err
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
