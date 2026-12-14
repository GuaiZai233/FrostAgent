//go:build plugins

package instance

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

// A reload pins an actual live object, not merely a plugin ID. No second
// candidate for the same slot is admitted until cleanup has finished.
type pluginReload struct {
	approval plugins.Entry
	live     *managedPlugin
	sticker  *stickerHost
}

func (r *Runtime) beginReload(ctx context.Context, id string, cancel context.CancelFunc) (*pluginReload, error) {
	p := &r.plugins
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.stopped || p.db == nil || p.instance != r.Engine.InstanceID || r.Scope.Context().Err() != nil {
		return nil, plugins.ErrCommand
	}
	if p.preparing[id] != nil {
		return nil, plugins.ErrConflict
	}
	var reload pluginReload
	switch {
	case id == plugins.Sticker && p.sticker != nil && p.sticker.valid():
		reload.approval, reload.sticker = p.sticker.entry, p.sticker
	case p.live[id] != nil:
		reload.approval, reload.live = p.live[id].approval, p.live[id]
	default:
		return nil, plugins.ErrCommand
	}
	// Serialize cache creation with uninstall. Compilation below never
	// creates files or reopens a potentially removed directory.
	if err := pluginCache(p.dir, id, false); err != nil {
		return nil, err
	}
	p.preparing[id] = cancel
	return &reload, nil
}

// reloadPlugin rebuilds exactly one active approval. It is not a management
// command: no package changes, approvals, SQL writes or fallback are permitted.
func (r *Runtime) reloadPlugin(ctx context.Context, id string) error {
	done, ok := r.Scope.Enter()
	if !ok {
		return context.Canceled
	}
	defer done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.Scope.Context(), cancel)()
	old, err := r.beginReload(ctx, id, cancel)
	if err != nil {
		return err
	}
	p := &r.plugins
	defer func() {
		p.mu.Lock()
		delete(p.preparing, id)
		p.mu.Unlock()
	}()

	// Do not block revocation or shutdown during SQL reads or VM startup.
	entries, err := plugins.Read(ctx, p.db, p.instance)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !old.approval.SameApproval(entry) {
			continue
		}
		if old.sticker != nil {
			return r.replaceSticker(ctx, entry, old.sticker)
		}
		return r.replaceManaged(ctx, id, entry, old.live)
	}
	return plugins.ErrConflict
}

func (r *Runtime) replaceSticker(ctx context.Context, entry plugins.Entry, old *stickerHost) error {
	p := &r.plugins
	candidate, err := p.prepareSticker(ctx, r, entry)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.stopped || p.sticker != old || r.Scope.Context().Err() != nil {
		err = plugins.ErrConflict
	} else {
		err = candidate.publish(ctx, old)
	}
	p.mu.Unlock()
	if err != nil {
		return errors.Join(err, candidate.close())
	}
	r.finishReplacement(old.close())
	return nil
}

func (r *Runtime) replaceManaged(ctx context.Context, id string, entry plugins.Entry, old *managedPlugin) error {
	p := &r.plugins
	var ready atomic.Bool
	ready.Store(true) // still unpublished; the approval is already durable
	candidate, err := p.prepareManaged(ctx, r, entry, old.counter, &ready)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.stopped || p.live[id] != old || r.Scope.Context().Err() != nil {
		p.mu.Unlock()
		return errors.Join(plugins.ErrConflict, candidate.Close())
	}
	next, err := candidate.Publish(ctx, old.Runtime)
	if err == nil {
		p.live[id] = &managedPlugin{next, entry, old.counter}
	}
	p.mu.Unlock()
	if err != nil {
		return err
	}
	r.finishReplacement(old.Close())
	return nil
}

// Publication is irreversible. A disposer failure is diagnostic only and
// must not cause callers to retry a successful swap.
func (r *Runtime) finishReplacement(err error) {
	if err != nil {
		r.Scope.Log().Warn(logs.SYSTEM, "旧插件实例清理失败，授权已撤销")
	}
}
