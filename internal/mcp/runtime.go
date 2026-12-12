package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// Directory mirrors foreground MCP registrations into one Engine's registry.
// The Manager can outlive that Engine; it never owns or retains its registry.
type Directory struct {
	mu       sync.Mutex
	manager  *Manager
	registry *toolruntime.Registry
	live     map[string]registeredTool
}

type runtimeBinding struct {
	manager              *Manager
	server               *ServerRuntime
	serverKey            string // Add/Update key may be trimmed; the wire name uses the persisted ID.
	target               ToolTarget
	name                 string
	generation, revision uint64
}

type registeredTool struct {
	binding runtimeBinding
	handle  toolruntime.Handle
}

func NewDirectory(m *Manager, r *toolruntime.Registry) *Directory {
	return &Directory{manager: m, registry: r, live: make(map[string]registeredTool)}
}

// Refresh serializes discovery with reconciliation, so an older observation
// cannot overwrite newer registrations. Invalid definitions fail individually.
func (d *Directory) Refresh() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	current := d.manager.runtimeTools()
	var retire []toolruntime.Handle
	var add []toolruntime.Registration
	for name, old := range d.live {
		if _, ok := current[old.binding]; !ok {
			retire = append(retire, old.handle)
			delete(d.live, name)
		}
	}
	for binding, def := range current {
		if _, ok := d.live[binding.name]; ok {
			continue
		}
		add = append(add, toolruntime.Registration{
			Owner: toolruntime.Owner{Source: toolruntime.MCP, ID: binding.target.ServerID, Generation: binding.generation},
			Tool:  core.ToolBinding{Definition: def, Execute: binding.execute},
			Check: binding.check,
		})
	}
	if len(retire) == 0 && len(add) == 0 {
		return nil
	}
	published := d.registry.PublishMCP(retire, add)
	var errs []error
	for binding := range current {
		if _, ok := d.live[binding.name]; ok {
			continue
		}
		h, ok := published[binding.name]
		if !ok {
			// Never log the untrusted schema or resolver's diagnostic text.
			errs = append(errs, fmt.Errorf("MCP registration rejected: %s", binding.name))
			continue
		}
		d.live[binding.name] = registeredTool{binding, h}
	}
	return errors.Join(errs...)
}

func (m *Manager) runtimeTools() map[runtimeBinding]core.Tool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !m.active {
		return nil
	}
	out := make(map[runtimeBinding]core.Tool)
	// Pin every server's state until the whole discovery view is captured.
	// The manager serializes these reads; no policy callbacks or I/O here.
	for _, s := range m.servers {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	for id, s := range m.servers {
		if !s.retired && s.cfg.Enabled && s.status == StatusConnected && s.session != nil {
			for _, item := range s.catalog.EffectiveItems() {
				if policy, ok := s.cfg.Tools[item.RemoteName]; ok && !policy.Enabled {
					continue
				}
				target := ToolTarget{ServerID: s.cfg.ID, RemoteName: item.RemoteName}
				name, ok := m.exposedNameLocked(target)
				if !ok {
					continue
				}
				binding := runtimeBinding{manager: m, server: s, serverKey: id, target: target, name: name, generation: s.generation, revision: item.revision}
				out[binding] = core.Tool{Name: name, Description: item.Description, Parameters: item.Parameters}
			}
		}
	}
	return out
}

func (b runtimeBinding) check(context.Context) error {
	_, _, reason, detail := b.server.admitTool(b.target.RemoteName, false, &b)
	if reason != "" {
		return core.NewToolFailure(core.ToolUnavailable, reason+"；"+detail, toolruntime.ErrUnavailable)
	}
	return nil
}

func (b runtimeBinding) execute(ctx context.Context, call core.ToolCall) (core.ToolExecutionResult, error) {
	var result core.ToolExecutionResult
	ctx = core.WithRawToolResultReceiver(ctx, func(value string) { result.RawResult = value })
	ctx = core.WithToolHistoryRestrictionReceiver(ctx, func() { result.HistoryRestricted = true })
	content, err := b.server.callBoundTool(ctx, b.target.RemoteName, call.Function.Arguments, false, &b)
	result.Content = content
	return result, err
}
