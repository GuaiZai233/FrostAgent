package pluginpoc

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"maps"
	"slices"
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

func (c Config) valid() bool {
	return c.Instance != "" && c.Generation != 0 && c.Resolve != nil
}

type receipt struct {
	Scope        Scope
	Registration uint64
	Owner        toolruntime.Owner
	Call         string
}

// Runtime adapts a demo package to one instance's registry. Its lock
// linearizes Close, replacement and Revoke against the native commit.
type Runtime struct {
	session *Session
	config  Config
	owner   toolruntime.Owner
	handles map[string]toolruntime.Handle
	fault   func(error)
	allowed func(Scope) bool // non-nil for managed demo packages
	count   func(context.Context, Scope) (string, error)

	declared Permissions // P6 only
	receipts []receipt   // P6 only
	mu       sync.Mutex
	active   bool
}

func (r *Runtime) Resources() *Resources { return r.session.Resources() }

// Candidate is owned by one host operation until publication succeeds.
// Publish closes a rejected candidate. TryPublish leaves it with the caller.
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
	live, err := c.TryPublish(ctx, old)
	if err != nil && c.live != nil {
		return nil, errors.Join(err, c.Close())
	}
	return live, err
}

// TryPublish transfers ownership only on success. The lifecycle host owns
// rollback and must close the candidate after releasing publication locks.
func (c *Candidate) TryPublish(ctx context.Context, old *Runtime) (*Runtime, error) {
	if c.live == nil {
		return nil, ErrDenied
	}
	if err := c.publish(ctx, old); err != nil {
		return nil, err
	}
	live := c.live
	c.live = nil
	return live, nil
}

func (c *Candidate) publish(ctx context.Context, old *Runtime) error {
	var previous []toolruntime.Handle
	if old != nil {
		// Let a count already inside the commit gate finish; no old bridge
		// can commit after the registration pointer changes.
		old.mu.Lock()
		defer old.mu.Unlock()
		if !old.active || old.config.Instance != c.live.config.Instance {
			return ErrDenied
		}
		previous = slices.Collect(maps.Values(old.handles))
	}
	return c.group.Publish(ctx, previous, func() {
		if old != nil {
			old.active = false
		}
		c.live.active = true
	})
}

func (r *Runtime) prepare(registry *toolruntime.Registry, tools []core.Tool) (*Candidate, error) {
	regs := make([]toolruntime.Registration, 0, len(tools))
	for _, tool := range tools {
		local := tool.Name
		name, err := toolruntime.PluginName(r.owner.ID, local)
		if err != nil {
			return nil, errors.Join(err, r.Close())
		}
		tool.Name = name
		regs = append(regs, toolruntime.Registration{
			Owner: r.owner,
			Tool: core.ToolBinding{Definition: tool, Execute: func(ctx context.Context, input core.ToolCall) (core.ToolExecutionResult, error) {
				return r.execute(ctx, input, local)
			}},
			Check: r.check,
		})
	}
	group, err := registry.PreparePlugin(regs...)
	if err != nil {
		return nil, errors.Join(err, r.Close())
	}
	r.handles = make(map[string]toolruntime.Handle, len(regs))
	for _, reg := range regs {
		name := reg.Tool.Definition.Name
		r.handles[name] = group.Handle(name)
	}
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
	if !ok || !r.active || s.Instance != r.config.Instance || s.Actor == "" || s.Session == "" || ctx.Err() != nil {
		return Scope{}, toolruntime.ErrUnavailable
	}
	if r.allowed != nil {
		ok = r.allowed(s)
	} else {
		ok = r.declared.Echo && r.config.Grants[s].Echo
	}
	if !ok {
		return Scope{}, toolruntime.ErrUnavailable
	}
	return s, nil
}

func (r *Runtime) Revoke(scope Scope) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.config.Grants, scope)
}

func (r *Runtime) execute(ctx context.Context, input core.ToolCall, local string) (core.ToolExecutionResult, error) {
	var empty core.ToolExecutionResult
	handle := r.handles[input.Function.Name]
	r.mu.Lock()
	scope, err := r.scopeLocked(ctx)
	r.mu.Unlock()
	if err != nil {
		return empty, err
	}
	admit := func(ctx context.Context) error {
		if err := handle.CheckPluginCall(ctx); err != nil {
			return err
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if live, err := r.scopeLocked(ctx); err != nil || live != scope {
			return ErrDenied
		}
		return nil
	}
	if r.allowed == nil {
		return r.invokeP6(ctx, input.Function.Arguments, scope, handle, admit)
	}
	args := input.Function.Arguments
	if len(args) > maxWire || !isJSONObject([]byte(args)) {
		return empty, ErrInvalid
	}
	if local == "echo" {
		var fields struct {
			Text *string `json:"text"`
		}
		limit := maxText
		if r.count != nil {
			// Reserve the longest count suffix before any irreversible commit.
			limit -= len(" #9007199254740991")
		}
		if jsonv2.Unmarshal([]byte(args), &fields, jsonv2.RejectUnknownMembers(true)) != nil || fields.Text == nil || len(*fields.Text) > limit {
			return empty, ErrInvalid
		}
	}
	payload := encode(struct {
		Name string `json:"name"`
		Args string `json:"args"`
	}{local, args})
	used := false
	checks := dispatchChecks{admit: admit, fault: r.fault, complete: func(ctx context.Context) error {
		if handle.CheckPluginCall(ctx) != nil {
			return ErrDenied
		}
		return nil
	}}
	data, err := r.session.invoke(ctx, payload, demoLimits, checks, func(ctx context.Context, method, payload string) (string, error) {
		if used {
			return "", ErrQuota
		}
		used = true
		if handle.CheckPluginCall(ctx) != nil {
			return "", ErrDenied
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		current, err := r.scopeLocked(ctx)
		if err != nil || current != scope {
			return "", ErrDenied
		}
		switch method {
		case "demo.echo":
			return payload, nil
		case "demo.count":
			if local == "echo" && r.count != nil && payload == "" {
				return r.count(ctx, current)
			}
		}
		return "", ErrDenied
	}, false)
	if err != nil {
		return empty, err
	}
	return core.ToolExecutionResult{Content: data}, nil
}

// UnregisterTools releases this generation's immutable handles only. The
// instance host may reclaim the names before pending VM disposal finishes.
func (r *Runtime) UnregisterTools() {
	for _, handle := range r.handles {
		handle.Dispose()
	}
}

// Close rejects new calls before interrupting the current one. A failed JS
// disposer cannot retain registration authority or keep the VM reachable.
func (r *Runtime) Close() error {
	r.mu.Lock()
	r.active = false
	r.mu.Unlock()
	return r.session.close(r.UnregisterTools)
}
