package pluginpoc

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const ToolName = "plugin__example__echo"

// Scope is produced by the Go host, never decoded from a wire request.
type Scope struct {
	Instance, Actor, Session string
	Epoch                    uint64
}

type Permissions struct{ Echo, Receipt bool }

// Resolve reads the trusted current scope (including live epoch). It must
// be local, nonblocking and must not re-enter Runtime. Grants are copied.
type Config struct {
	Instance   string
	Generation uint64
	Resolve    func(context.Context) (Scope, bool)
	Grants     map[Scope]Permissions
}

// The repository demo uses per-call grants. A managed instance instead
// supplies a fixed package identity and an immutable authorization snapshot.
type binding struct {
	id      string
	allowed func(Scope) bool
	count   func(context.Context, Scope) (string, error)
}

// Count commits before JS formats the result. Reserve the longest suffix
// (2^53-1) at admission, including when this call crosses a decimal boundary.
func (b binding) inputLimit() int {
	if b.count != nil {
		return maxText - len(" #9007199254740991")
	}
	return maxText
}

type receipt struct {
	Scope        Scope
	Registration uint64
	Owner        toolruntime.Owner
	Call         string
}

// Runtime owns its registration exclusively. Close and Revoke linearize
// against the bounded, in-memory receipt commit under the same lock.
type Runtime struct {
	*resourceMonitor
	config   Config
	binding  binding
	declared Permissions
	owner    toolruntime.Owner
	handle   toolruntime.Handle
	gate     chan struct{}
	stopped  chan struct{}
	vm       *vm // only while holding gate
	next     uint64

	mu       sync.Mutex
	active   bool
	cancel   context.CancelFunc
	receipts []receipt
	once     sync.Once
	closeErr error
}

func start(ctx context.Context, registry *toolruntime.Registry, cfg Config, declared Permissions, source string) (*Runtime, error) {
	candidate, err := prepareBound(ctx, registry, cfg, declared, source, binding{id: "example"})
	if err != nil {
		return nil, err
	}
	return candidate.Publish(ctx, nil)
}

// Candidate is owned by one host operation until Publish consumes it. A
// failed publication closes only the unpublished VM, never the previous one.
type Candidate struct {
	live  *Runtime
	group *toolruntime.PluginGroup
}

func (c *Candidate) Close() error {
	if c.live == nil {
		return nil
	}
	r := c.live
	c.live = nil
	return r.Close()
}

func (c *Candidate) Publish(ctx context.Context, old *Runtime) (*Runtime, error) {
	if c.live == nil {
		return nil, ErrDenied
	}
	if err := c.publish(ctx, old); err != nil {
		return nil, errors.Join(err, c.Close())
	}
	live := c.live
	c.live = nil
	return live, nil
}

func (c *Candidate) publish(ctx context.Context, old *Runtime) error {
	var previous []toolruntime.Handle
	if old != nil {
		// A count already inside the commit gate finishes first. The old
		// bridge cannot enter again after the registration pointer changes.
		old.mu.Lock()
		defer old.mu.Unlock()
		if !old.active || old.config.Instance != c.live.config.Instance {
			return ErrDenied
		}
		previous = []toolruntime.Handle{old.handle}
	}
	return c.group.Publish(ctx, previous, func() {
		if old != nil {
			old.active = false
		}
		c.live.active = true
	})
}

func prepareBound(ctx context.Context, registry *toolruntime.Registry, cfg Config, declared Permissions, source string, b binding) (*Candidate, error) {
	if registry == nil || cfg.Instance == "" || cfg.Generation == 0 || cfg.Resolve == nil || !declared.Echo {
		return nil, ErrDenied
	}
	cfg.Grants = maps.Clone(cfg.Grants)
	v, err := newVM(ctx, source)
	if err != nil {
		return nil, err
	}
	name, err := v.call(ctx, request{1, "start", "start", ""}, nil)
	if err != nil {
		return nil, err
	}
	if name != "echo" {
		return nil, ErrRuntime
	}
	r := &Runtime{
		resourceMonitor: v.resourceMonitor,
		config:          cfg, declared: declared, vm: v,
		binding: b,
		owner:   toolruntime.Owner{Source: toolruntime.Plugin, ID: b.id, Generation: cfg.Generation},
		gate:    make(chan struct{}, 1), stopped: make(chan struct{}),
	}
	definition := core.Tool{
		Name: "plugin__" + b.id + "__echo", Description: "Return the supplied text as data (up to 4096 UTF-8 bytes).",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string", "maxLength": b.inputLimit()}},
			"required":   []string{"text"}, "additionalProperties": false,
		},
	}
	if b.count != nil {
		definition.Description = "Increment this instance's demo counter and return the supplied text (up to 4078 UTF-8 bytes) with the new count."
	}
	group, err := registry.PreparePlugin(toolruntime.Registration{Owner: r.owner, Tool: core.ToolBinding{Definition: definition, Execute: r.execute}, Check: r.check})
	if err != nil {
		return nil, errors.Join(err, r.Close())
	}
	r.handle = group.Handle(definition.Name)
	return &Candidate{live: r, group: group}, nil
}

func (r *Runtime) check(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.scopeLocked(ctx)
	return err
}

func (r *Runtime) scopeLocked(ctx context.Context) (Scope, error) {
	s, ok := r.config.Resolve(ctx)
	granted := r.config.Grants[s].Echo
	if r.binding.allowed != nil {
		granted = r.binding.allowed(s)
	}
	if !ok || !r.active || s.Instance != r.config.Instance || s.Actor == "" || s.Session == "" || !r.declared.Echo || !granted || ctx.Err() != nil {
		return Scope{}, toolruntime.ErrUnavailable
	}
	return s, nil
}

func (r *Runtime) Revoke(scope Scope) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.config.Grants, scope)
}

func (r *Runtime) execute(ctx context.Context, input core.ToolCall) (core.ToolExecutionResult, error) {
	var empty core.ToolExecutionResult
	var args struct {
		Text *string `json:"text"`
	}
	if !decode(input.Function.Arguments, &args) || args.Text == nil || len(*args.Text) > r.binding.inputLimit() {
		return empty, ErrInvalid
	}
	r.mu.Lock()
	scope, err := r.scopeLocked(ctx)
	r.mu.Unlock()
	if err != nil {
		return empty, err
	}
	select {
	case <-ctx.Done():
		return empty, ctx.Err()
	case <-r.stopped:
		return empty, ErrDenied
	case r.gate <- struct{}{}:
	}
	defer func() { <-r.gate }()
	if err = r.handle.CheckPluginCall(ctx); err != nil {
		return empty, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	live, err := r.scopeLocked(ctx)
	if err != nil || live != scope {
		r.mu.Unlock()
		return empty, ErrDenied
	}
	r.cancel = cancel
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.cancel = nil; r.mu.Unlock() }()
	r.next++
	id := strconv.FormatUint(r.next, 10)
	used := false
	data, err := r.vm.call(ctx, request{1, id, "invoke", *args.Text}, func(ctx context.Context, req request) (string, error) {
		if used {
			return "", ErrQuota
		}
		used = true
		if r.handle.CheckPluginCall(ctx) != nil {
			return "", ErrDenied
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		current, err := r.scopeLocked(ctx)
		if err != nil || current != scope {
			return "", ErrDenied
		}
		switch req.Method {
		case "demo.echo":
			return req.Payload, nil
		case "demo.count":
			if r.binding.count == nil || req.Payload != "" {
				return "", ErrDenied
			}
			return r.binding.count(ctx, current)
		case "demo.receipt":
			// No arbitrary data, I/O, or persistence. Only test fixtures declare this.
			if !r.declared.Receipt || !r.config.Grants[scope].Receipt {
				return "", ErrDenied
			}
			if len(r.receipts) >= 64 {
				return "", ErrQuota
			}
			r.receipts = append(r.receipts, receipt{scope, r.handle.ID(), r.owner, id})
			return id, nil
		default:
			return "", ErrDenied
		}
	})
	if err != nil {
		return empty, err
	}
	if r.binding.allowed != nil && r.handle.CheckPluginCall(ctx) != nil {
		return empty, ErrDenied
	}
	return core.ToolExecutionResult{Content: data}, nil
}

// Close rejects new calls before interrupting the current one. A failed JS
// disposer cannot retain registration authority or keep the VM reachable.
func (r *Runtime) Close() error {
	r.once.Do(func() {
		r.mu.Lock()
		r.active = false
		close(r.stopped)
		if r.cancel != nil {
			r.cancel()
		}
		r.mu.Unlock()
		r.gate <- struct{}{}
		defer func() { <-r.gate }()
		r.handle.Dispose()
		data, err := r.vm.call(context.Background(), request{1, "stop", "stop", ""}, nil)
		r.vm = nil
		if err != nil {
			r.closeErr = err
		} else if data != "disposed" {
			r.closeErr = ErrRuntime
		}
	})
	return r.closeErr
}
