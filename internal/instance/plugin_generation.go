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

// Management must take the instance operation lock before the set lock and
// never wait for an operation that might itself be draining the runtime scope.
type reloadGuard func() (unlock func(), err error)

func (p *pluginSet) lockReload(guard reloadGuard) (func(), error) {
	if guard == nil {
		p.mu.Lock()
		return p.mu.Unlock, nil
	}
	release, err := guard()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	return func() {
		p.mu.Unlock()
		release()
	}, nil
}

func (r *Runtime) beginReload(ctx context.Context, id, revision string, cancel context.CancelFunc, guard reloadGuard) (*pluginReload, error) {
	p := &r.plugins
	unlock, err := p.lockReload(guard)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
		// No reservation. An outdated card still needs a conflict response
		// after disable, revocation or uninstall.
		return nil, nil
	}
	if revision != "" && reload.approval.Status().Revision != revision {
		return nil, plugins.ErrConflict
	}
	// Serialize cache creation with uninstall. Compilation below never
	// creates files or reopens a potentially removed directory.
	if err := pluginCache(p.dir, id, false); err != nil {
		return nil, err
	}
	p.preparing[id] = cancel
	return &reload, nil
}

func (r *Runtime) reloadPlugin(ctx context.Context, id string) error {
	return r.reloadApproved(ctx, id, "", nil)
}

// reloadApproved rebuilds exactly one active approval. No package changes,
// approvals, SQL writes or fallback are permitted.
func (r *Runtime) reloadApproved(ctx context.Context, id, revision string, guard reloadGuard) (err error) {
	done, ok := r.Scope.Enter()
	if !ok {
		return plugins.ErrCommand
	}
	defer done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.Scope.Context(), cancel)()
	old, err := r.beginReload(ctx, id, revision, cancel, guard)
	if err != nil {
		return err
	}
	p := &r.plugins
	if old != nil {
		defer func() {
			p.mu.Lock()
			delete(p.preparing, id)
			p.mu.Unlock()
			// VM initialization may wrap or discard its cancellation error.
			if err != nil && ctx.Err() != nil {
				err = plugins.ErrConflict
			}
		}()
	} else if revision == "" {
		return plugins.ErrCommand
	}

	// Do not block revocation or shutdown during SQL reads or VM startup.
	entries, err := plugins.Read(ctx, p.db, p.instance)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if old == nil {
			if s := entry.Status(); s.ID == id && s.Revision == revision {
				return plugins.ErrCommand
			}
			continue
		}
		if old.approval.SameApproval(entry) {
			return r.replacePlugin(ctx, id, entry, old, guard)
		}
	}
	return plugins.ErrConflict
}

func (r *Runtime) replacePlugin(ctx context.Context, id string, entry plugins.Entry, old *pluginReload, guard reloadGuard) error {
	p := &r.plugins
	publish := func(swap func() error) error {
		unlock, err := p.lockReload(guard)
		if err != nil {
			return err
		}
		defer unlock()
		if p.stopped || r.Scope.Context().Err() != nil || ctx.Err() != nil ||
			(old.sticker != nil && p.sticker != old.sticker) || (old.live != nil && p.live[id] != old.live) {
			return plugins.ErrConflict
		}
		return swap()
	}
	if old.sticker != nil {
		candidate, err := p.prepareSticker(ctx, r, entry)
		if err != nil {
			return err
		}
		if err := publish(func() error { return candidate.publish(ctx, old.sticker) }); err != nil {
			return errors.Join(err, candidate.close())
		}
		r.finishReplacement(old.sticker.close())
		return nil
	}
	var ready atomic.Bool
	ready.Store(true) // still unpublished; the approval is already durable
	candidate, err := p.prepareManaged(ctx, r, entry, old.live.counter, &ready)
	if err != nil {
		return err
	}
	err = publish(func() error {
		next, err := candidate.Publish(ctx, old.live.Runtime)
		if err == nil {
			p.live[id] = &managedPlugin{next, entry, old.live.counter}
		}
		return err
	})
	if err != nil {
		return errors.Join(err, candidate.Close())
	}
	r.finishReplacement(old.live.Close())
	return nil
}

// Publication is irreversible. A disposer failure is diagnostic only and
// must not cause callers to retry a successful swap.
func (r *Runtime) finishReplacement(err error) {
	if err != nil {
		r.Scope.Log().Warn(logs.SYSTEM, "旧插件实例清理失败，授权已撤销")
	}
}
