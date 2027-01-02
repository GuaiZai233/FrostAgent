//go:build plugins

package agentts

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Only this step's actual model calls may spend the foreground request. Check
// the whole batch before executing any member. Neither a public call ID nor a
// tool name can rebind a continuation to a later registration.
func (d *dialogue) query(ctx context.Context, calls []core.ToolCall) ([]string, string, error) {
	toolCtx, tools := d.toolCtx, d.catalog
	if !d.called || len(d.history) == 0 || !slices.Equal(calls, d.history[len(d.history)-1].ToolCalls) {
		return nil, "", pluginpoc.ErrDenied
	}
	ids := make(map[string]bool, len(calls))
	batch := make([]*toolruntime.Invocation, len(calls))
	for i, call := range calls {
		name, args := call.Function.Name, strings.TrimSpace(call.Function.Arguments)
		if call.ID == "" || ids[call.ID] || (call.Type != "" && call.Type != "function") ||
			(args != "" && (!strings.HasPrefix(args, "{") || !json.Valid([]byte(args)))) {
			return nil, "", pluginpoc.ErrInvalid
		}
		ids[call.ID] = true
		if _, allowed := d.tools[name]; !allowed || !tools.Available(toolCtx, name) {
			return nil, "", pluginpoc.ErrDenied
		}
		batch[i], _ = tools.Bind(call)
	}
	var warning string
	values := make([]string, len(batch))
	for i, invocation := range batch {
		if err := d.live(); err != nil {
			return nil, "", err
		}
		fn := calls[i].Function
		review := d.gate.ReviewArguments(ctx, fn.Name, fn.Arguments)
		if review.Rejected {
			values[i] = review.Replacement
			continue
		}
		if review.Warning != "" {
			warning = review.Warning
		}
		result, err := invocation.ExecuteGuarded(toolCtx, nil, d.live)
		if err != nil || !tools.Available(toolCtx, fn.Name) {
			return nil, "", pluginpoc.ErrDenied
		}
		d.results[fn.Name] = true
		review = d.gate.ReviewResult(ctx, fn.Name, result.Content)
		if review.Rejected {
			values[i] = review.Replacement
		} else {
			values[i] = result.Content
		}
		if review.Warning != "" {
			warning = review.Warning
		}
	}
	return values, warning, nil
}
