//go:build plugins

package llm

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// PluginHost exposes the installed P1 registry to the Go instance assembly,
// not to JS. Only live foreground runs may enter this experimental boundary.
func (e *Engine) PluginHost() (*toolruntime.Registry, func(context.Context) (RunContext, bool)) {
	return e.pluginHost(false)
}

// StickerPluginHost is only given to the verified sticker package adapter.
// Temporary turns still pass normal run gates, but do not write tool history.
func (e *Engine) StickerPluginHost() (*toolruntime.Registry, func(context.Context) (RunContext, bool)) {
	return e.pluginHost(true)
}

func (e *Engine) pluginHost(temporary bool) (*toolruntime.Registry, func(context.Context) (RunContext, bool)) {
	return e.toolRegistry, func(ctx context.Context) (RunContext, bool) {
		run, ok := RunContextFromContext(ctx)
		child, _ := ctx.Value(subagentCatalogKey{}).(bool)
		return run, ok && !child && !run.Mock && !run.Proactive && (temporary || run.TempChat == nil) && run.InstanceID == e.InstanceID && e.validToolRun(ctx, run)
	}
}

// DisableStickerProvider retires the native registrations exactly once. The
// plugin manager owns disposal of its own generation's handles. An explicit
// empty policy prevents lazy native initialization and automatic fallback.
func (e *Engine) DisableStickerProvider() {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	e.policy.current.Store(&policyProvider{})
	for _, h := range e.policy.native {
		h.Dispose()
	}
	e.policy.native = nil
}

func (e *Engine) EnableStickerPlugin(send toolruntime.Handle, guidance string, policy DialoguePolicy) error {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	if e.policyProvider().decide != nil || policy == nil || len(guidance) > 64<<10 || e.toolRegistry == nil || !e.toolRegistry.HasStickerSender(send) {
		return toolruntime.ErrUnavailable
	}
	p := e.stickerProvider(policy)
	p.handle, p.guidance = send, guidance
	e.policy.current.Store(p)
	return nil
}

// PublishStickerPlugin binds the dialogue provider to the exact alias group
// at publication. activate is the host's nonblocking admission-bit swap.
func (e *Engine) PublishStickerPlugin(ctx context.Context, group *toolruntime.PluginGroup, previous []toolruntime.Handle, guidance string, policy DialoguePolicy, activate func()) error {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	current := e.policyProvider()
	if policy == nil || activate == nil || guidance == "" || len(guidance) > 64<<10 || e.toolRegistry == nil ||
		group == nil || !group.IsStickerGroup(e.toolRegistry) ||
		(len(previous) == 0 && current.decide != nil) ||
		(len(previous) != 0 && (len(previous) != 2 || current.handle != previous[0])) {
		return toolruntime.ErrUnavailable
	}
	p := e.stickerProvider(policy)
	p.handle, p.guidance = group.Handle("send_sticker"), guidance
	return group.Publish(ctx, previous, func() {
		activate()
		e.policy.current.Store(p)
	})
}

// RestoreGoStickerProvider is the explicit rollback. Keep registrations hidden
// until every original tool is restored. Failed rollback leaves the slot off.
func (e *Engine) RestoreGoStickerProvider() error {
	e.policy.mu.Lock()
	defer e.policy.mu.Unlock()
	if e.policyProvider().legacy != nil {
		return nil
	}
	if e.policyProvider().decide != nil || e.toolRegistry == nil {
		return toolruntime.ErrUnavailable
	}
	var native []toolruntime.Handle
	for _, tool := range e.policy.originals {
		h, err := e.RegisterBuiltin(e.toolRegistry, tool, false)
		if err != nil {
			for _, registered := range native {
				registered.Dispose()
			}
			return err
		}
		native = append(native, h)
	}
	e.policy.native = native
	e.policy.current.Store(e.nativePolicy())
	return nil
}
