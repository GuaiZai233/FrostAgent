package pluginpoc

import (
	"context"
	"errors"
	"maps"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// The repository P6 proof predates startup declarations and still exchanges
// raw text. Keep its fixture protocol separate from verified packages.
func start(ctx context.Context, registry *toolruntime.Registry, cfg Config, declared Permissions, source string) (*Runtime, error) {
	if registry == nil || !cfg.valid() || !declared.Echo {
		return nil, ErrDenied
	}
	s, name, err := openSession(ctx, source, demoLimits)
	if err != nil {
		return nil, err
	}
	if name != "echo" {
		return nil, errors.Join(ErrRuntime, s.Close())
	}
	cfg.Grants = maps.Clone(cfg.Grants)
	r := &Runtime{
		session: s, config: cfg, declared: declared,
		owner: toolruntime.Owner{Source: toolruntime.Plugin, ID: "example", Generation: cfg.Generation},
	}
	candidate, err := r.prepare(registry, []core.Tool{{
		Name: "echo", Description: "Return the supplied text as data (up to 4096 UTF-8 bytes).",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string", "maxLength": maxText}},
			"required":   []string{"text"}, "additionalProperties": false,
		},
	}})
	if err != nil {
		return nil, err
	}
	return candidate.Publish(ctx, nil)
}

func (r *Runtime) invokeP6(ctx context.Context, args string, scope Scope, handle toolruntime.Handle, admit func(context.Context) error) (core.ToolExecutionResult, error) {
	var empty core.ToolExecutionResult
	var fields struct {
		Text *string `json:"text"`
	}
	if !decode(args, &fields) || fields.Text == nil || len(*fields.Text) > maxText {
		return empty, ErrInvalid
	}
	used := false
	data, err := r.session.dispatch(ctx, "invoke", *fields.Text, demoLimits, dispatchChecks{admit: admit}, func(ctx context.Context, req request) (string, error) {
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
		switch req.Method {
		case "demo.echo":
			return req.Payload, nil
		case "demo.receipt":
			if !r.declared.Receipt || !r.config.Grants[scope].Receipt {
				return "", ErrDenied
			}
			if len(r.receipts) >= 64 {
				return "", ErrQuota
			}
			r.receipts = append(r.receipts, receipt{scope, handle.ID(), r.owner, req.ID})
			return req.ID, nil
		default:
			return "", ErrDenied
		}
	})
	if err != nil {
		return empty, err
	}
	return core.ToolExecutionResult{Content: data}, nil
}
