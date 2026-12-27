//go:build plugins

package instance

import (
	"context"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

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

// A reload pins the exact live generation and reserves its slot until cleanup.
func (r *Runtime) beginReload(ctx context.Context, id, revision string, cancel context.CancelFunc, guard reloadGuard) (*managedPlugin, *reloadReservation, error) {
	p := &r.plugins
	unlock, err := p.lockReload(guard)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if p.stopped || p.db == nil || r.Engine == nil || p.instance != r.Engine.InstanceID || r.Scope.Context().Err() != nil {
		return nil, nil, plugins.ErrCommand
	}
	if p.preparing[id] != nil {
		return nil, nil, plugins.ErrConflict
	}
	old := p.live[id]
	if old == nil || !old.valid() {
		// No reservation. An outdated card still needs a conflict response
		// after disable, revocation or uninstall.
		return nil, nil, nil
	}
	if revision != "" && old.approval.Status().Revision != revision {
		return nil, nil, plugins.ErrConflict
	}
	// Serialize cache creation with uninstall. Compilation below never
	// creates files or reopens a potentially removed directory.
	if err := pluginCache(p.dir, id, false); err != nil {
		return nil, nil, err
	}
	reservation := &reloadReservation{cancel: cancel}
	p.preparing[id] = reservation
	return old, reservation, nil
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
	old, reservation, err := r.beginReload(ctx, id, revision, cancel, guard)
	if err != nil {
		return err
	}
	p := &r.plugins
	if old != nil {
		defer func() {
			if p.reloadCleanupHook != nil {
				p.reloadCleanupHook()
			}
			p.mu.Lock()
			if p.preparing[id] == reservation {
				delete(p.preparing, id)
			}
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
			return r.replacePlugin(ctx, id, old, guard)
		}
	}
	return plugins.ErrConflict
}

func (r *Runtime) replacePlugin(ctx context.Context, id string, old *managedPlugin, guard reloadGuard) error {
	p := &r.plugins
	candidate, err := p.lifecycle.Prepare(ctx, id, old.run.Generation)
	if err != nil {
		if !old.valid() {
			return errors.Join(plugins.ErrConflict, err)
		}
		return err
	}
	unlock, err := p.lockReload(guard)
	if err != nil {
		return errors.Join(err, candidate.Abort())
	}
	if p.stopped || r.Scope.Context().Err() != nil || ctx.Err() != nil || p.live[id] != old || !old.valid() {
		unlock()
		return errors.Join(plugins.ErrConflict, candidate.Abort())
	}
	err = candidate.CommitLocked(ctx, unlock)
	if err != nil && !old.valid() {
		// The old generation faulted after preparation. Never replay or report
		// this as an internal failure when the published target is already gone.
		return errors.Join(plugins.ErrConflict, err)
	}
	return err
}

// Publication is irreversible. A disposer failure is diagnostic only and
// must not cause callers to retry a successful swap.
func (r *Runtime) finishReplacement(err error) {
	if err != nil {
		r.Scope.Log().Warn(logs.SYSTEM, "旧插件实例清理失败，授权已撤销")
	}
}
