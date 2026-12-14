//go:build plugins

package instance

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// The manager serializes administrative mutations with instance replacement,
// backup and removal. The set lock also covers independent activation/stop.
// Execution never takes either lock: retirement waits for the exact VM gate.
type pluginSet struct {
	mu                    sync.Mutex
	db                    *storage.DB
	instance, dir, prefix string
	sticker               *stickerHost
	stopped               bool
	live                  map[string]*managedPlugin
	preparing             map[string]context.CancelFunc
	changes               atomic.Uint64 // detect administrative writes during an unlocked status read
	failures              map[string]string
}

var pluginGeneration atomic.Uint64

func newPluginSet(h runtimeHost) pluginSet {
	return pluginSet{
		db: h.db, instance: h.instanceID, dir: h.dir, prefix: h.prefix,
		live: make(map[string]*managedPlugin), preparing: make(map[string]context.CancelFunc), failures: make(map[string]string),
	}
}

func (p *pluginSet) start(r *Runtime) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.db == nil {
		return
	}
	ctx := r.Scope.Context()
	entries, err := plugins.Read(ctx, p.db, p.instance)
	if err != nil {
		r.Scope.Log().Warn(logs.SYSTEM, "无法读取插件状态，跳过插件启动")
		return
	}
	for _, entry := range entries {
		s := entry.Status()
		if !s.Enabled || s.Error != "" {
			continue
		}
		if s.ID == plugins.Sticker {
			p.activateSticker(ctx, r, entry)
			continue
		}
		ready, err := p.prepare(ctx, r, &entry)
		if err != nil {
			p.failures[s.ID] = "plugin activation failed"
			continue
		}
		ready.Store(true)
	}
}

func (p *pluginSet) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	p.retireSticker()
	for id := range p.live {
		p.retire(id)
	}
}

func (p *pluginSet) retire(id string) {
	if live := p.live[id]; live != nil {
		delete(p.live, id)
		if cancel := p.preparing[id]; cancel != nil {
			cancel()
		}
		// Close revokes authority and cancels the in-flight VM even when
		// Cordis disposal itself fails. Never replay the invocation.
		if live.Close() != nil {
			p.failures[id] = "plugin disposal failed"
		}
	}
}

// Pin a direct child of a trusted handle. Lstat alone is not sufficient:
// OpenRoot follows links within its parent, including a sibling instance.
func cacheChild(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, plugins.ErrCommand
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	after, checkErr := parent.Lstat(name)
	if err != nil || checkErr != nil || !after.IsDir() || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, opened) || !os.SameFile(after, opened) {
		child.Close()
		return nil, plugins.ErrCommand
	}
	return child, nil
}

// Start at the manager's data root even when a broken instance has no
// Runtime. Cache files never confer authority and are never executed.
func pluginCache(dir, id string, remove bool) error {
	data, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer data.Close()
	instance, err := cacheChild(data, filepath.Base(dir))
	if err != nil {
		return err
	}
	defer instance.Close()
	if !remove {
		if err := instance.Mkdir("plugins", 0700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	cache, err := cacheChild(instance, "plugins")
	if remove && os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer cache.Close()
	if remove {
		// RemoveAll never traverses a link at its final component.
		return cache.RemoveAll(id)
	}
	if err := cache.Mkdir(id, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	leaf, err := cacheChild(cache, id)
	if err != nil {
		return err
	}
	return leaf.Close()
}

// The immutable approval can be read during candidate construction. The
// mutable SQL cursor is handed off under the retiring VM's commit gate, so
// increments during preparation are never lost or overwritten by a stale CAS.
type managedPlugin struct {
	*pluginpoc.Runtime
	approval plugins.Entry
	counter  *plugins.Entry
}

func (p *pluginSet) prepare(ctx context.Context, r *Runtime, entry *plugins.Entry) (*atomic.Bool, error) {
	if err := pluginCache(p.dir, entry.Status().ID, false); err != nil {
		return nil, err
	}
	ready := new(atomic.Bool)
	candidate, err := p.prepareManaged(ctx, r, *entry, entry, ready)
	if err != nil {
		return nil, err
	}
	live, err := candidate.Publish(ctx, nil)
	if err != nil {
		return nil, err
	}
	p.live[entry.Status().ID] = &managedPlugin{live, *entry, entry}
	return ready, nil
}

func (p *pluginSet) prepareManaged(ctx context.Context, r *Runtime, entry plugins.Entry, counter *plugins.Entry, ready *atomic.Bool) (*pluginpoc.Candidate, error) {
	pkg, err := entry.Activation()
	if err != nil {
		return nil, err
	}
	registry, resolve := r.Engine.PluginHost()
	life := r.Scope.Context()
	cfg := pluginpoc.Managed{
		Config: pluginpoc.Config{Instance: p.instance, Generation: pluginGeneration.Add(1), Resolve: func(ctx context.Context) (pluginpoc.Scope, bool) {
			run, ok := resolve(ctx)
			return pluginpoc.Scope{Instance: run.InstanceID, Actor: run.ActorUserID, Session: run.SessionID, Epoch: run.Epoch}, ok && life.Err() == nil
		}},
		GrantsForPackage: entry.Status().Grants,
		Allowed:          func(s pluginpoc.Scope) bool { return ready.Load() && entry.Allows(s.Session) },
		Count: func(ctx context.Context, s pluginpoc.Scope) (string, error) {
			commit, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(life, cancel)
			defer stop()
			if life.Err() != nil {
				return "", pluginpoc.ErrDenied
			}
			return counter.Increment(commit, p.db, p.instance, s.Session)
		},
	}
	return pluginpoc.PrepareVerified(ctx, registry, pkg, cfg)
}

// change holds the set lock. Re-read after draining so an already committed
// counter increment can never be overwritten by an administrative snapshot.
func (p *pluginSet) change(ctx context.Context, r *Runtime, entries []plugins.Entry, cmd plugins.Command) error {
	for idx, entry := range entries {
		if entry.Status().ID != cmd.ID {
			continue
		}
		next, err := entry.Change(cmd)
		if err != nil {
			return err
		}
		defer p.changes.Add(1)
		delete(p.failures, cmd.ID)
		if cmd.ID == plugins.Sticker {
			return p.changeSticker(ctx, r, next, cmd)
		}
		if p.live[cmd.ID] != nil {
			p.retire(cmd.ID)
			fresh, err := plugins.Read(ctx, p.db, p.instance)
			if err != nil {
				return err
			}
			next, err = fresh[idx].Change(cmd)
			if err != nil {
				return err
			}
		}
		var ready *atomic.Bool
		if cmd.Action == "install" || cmd.Action == "upgrade" {
			if err := pluginCache(p.dir, cmd.ID, false); err != nil {
				return err
			}
		}
		if cmd.Action == "enable" && r != nil && !p.stopped && r.Scope.Context().Err() == nil {
			ready, err = p.prepare(ctx, r, &next)
			if err != nil {
				return err
			}
		}
		if err := next.Save(ctx, p.db, p.instance); err != nil {
			p.retire(cmd.ID)
			p.failures[cmd.ID] = "plugin update failed; reload and retry"
			return err
		}
		if ready != nil {
			ready.Store(true)
		}
		if cmd.Action == "uninstall" || cmd.Action == "purge" {
			if pluginCache(p.dir, cmd.ID, true) != nil {
				p.failures[cmd.ID] = "cache cleanup failed"
			}
		}
		return nil
	}
	return plugins.ErrCommand
}

func (m *Manager) servePlugins(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if managementauth.Authorize(r.Context(), r.Header, m.mcpGetenv) != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]string{"error": "unauthorized"})
		return
	}
	var cmd plugins.Command
	switch r.Method {
	case http.MethodPost:
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2*plugins.MaxArtifact))
		if err != nil || json.Unmarshal(body, &cmd, json.RejectUnknownMembers(true)) != nil || cmd.Action == "" ||
			(cmd.Action == "reload" && !validReload(body)) {
			writeError(w, plugins.ErrCommand)
			return
		}
	case http.MethodGet:
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	i, err := m.lookup(id)
	if err != nil {
		writeError(w, err)
		return
	}
	if cmd.Action == "reload" {
		m.servePluginReload(w, r, i, cmd)
		return
	}
	lock, unlock := i.op.TryRLock, i.op.RUnlock
	if r.Method == http.MethodPost {
		lock, unlock = i.op.TryLock, i.op.Unlock
	}
	if !lock() {
		writeError(w, ErrBusy)
		return
	}
	defer unlock()
	if current, err := m.lookup(id); err != nil || current != i {
		writeError(w, ErrBusy)
		return
	}
	if m.shutdown.Err() != nil {
		writeError(w, ErrClosing)
		return
	}
	if r.Method == http.MethodPost {
		if err := m.rejectDeleting(id); err != nil {
			writeError(w, err)
			return
		}
	}
	i.mu.RLock()
	rt := i.runtime
	i.mu.RUnlock()
	var p *pluginSet
	if rt != nil {
		p = &rt.plugins
	} else {
		// A failed instance build must not prevent revocation or removal.
		offline := newPluginSet(runtimeHost{dir: m.dir(id), instanceID: id, db: m.db})
		p = &offline
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entries, err := plugins.Read(r.Context(), m.db, id)
	if err == nil && r.Method == http.MethodPost {
		err = p.change(r.Context(), rt, entries, cmd)
		if err == nil {
			entries, err = plugins.Read(r.Context(), m.db, id)
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, plugins.ErrConflict), errors.Is(err, storage.ErrModulePayloadConflict):
			writeError(w, ErrBusy)
		case errors.Is(err, plugins.ErrArtifact), errors.Is(err, plugins.ErrVersion), errors.Is(err, plugins.ErrCommand), errors.Is(err, plugins.ErrRecord):
			writeError(w, err)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]string{"error": "plugin operation failed; reload before retrying"})
		}
		return
	}
	writeJSON(w, map[string]any{"plugins": p.statuses(entries)})
}

type pluginStatus struct {
	plugins.Status
	Resources *pluginpoc.Resources `json:"resources,omitempty"`
}

// The set lock pins the published generation. Never attach a VM's counters
// to a different persisted approval, even if the plugin ID still matches.
func (p *pluginSet) statuses(entries []plugins.Entry) []pluginStatus {
	statuses := make([]pluginStatus, 0, len(entries))
	for _, entry := range entries {
		s := pluginStatus{Status: entry.Status()}
		if s.Error == "" {
			s.Error = p.failures[s.ID]
		}
		if s.ID == plugins.Sticker {
			h := p.sticker
			s.Active = h != nil && h.active.Load()
			if s.Active && s.Error == "" && h.valid() && h.entry.SameApproval(entry) {
				s.Resources = h.vm.Resources()
			}
		} else if live := p.live[s.ID]; live != nil {
			s.Active = true
			if s.Error == "" && live.approval.SameApproval(entry) {
				s.Resources = live.Resources()
			}
		}
		statuses = append(statuses, s)
	}
	return statuses
}

// Reject even zero-valued or null fields from the other management commands.
func validReload(body []byte) bool {
	var c struct {
		Action   string `json:"action"`
		ID       string `json:"id"`
		Revision string `json:"revision"`
		Confirm  bool   `json:"confirm"`
	}
	return json.Unmarshal(body, &c, json.RejectUnknownMembers(true)) == nil &&
		c.Action == "reload" && c.Confirm && c.Revision != "" &&
		(c.ID == plugins.Bundled || c.ID == plugins.Local || c.ID == plugins.Sticker)
}

var errReloadUnauthorized = errors.New("unauthorized")

// The caller owns i.op. A listener's token may have rotated while the VM was
// being prepared. Recheck it and the exact published runtime before swapping.
func (m *Manager) checkReload(r *http.Request, i *managed, rt *Runtime) error {
	if _, err := managementauth.Authenticate(r.Context(), r.Header, m.mcpGetenv); err != nil {
		return errReloadUnauthorized
	}
	if m.shutdown.Err() != nil {
		return ErrClosing
	}
	i.mu.RLock()
	current := i.runtime
	i.mu.RUnlock()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if current != rt || m.instances[i.id] != i {
		return ErrBusy
	}
	for _, info := range m.registry.Instances {
		if info.ID == i.id {
			if info.Deleting {
				return ErrDeleting
			}
			if !info.Enabled || rt == nil || rt.Engine.InstanceID != i.id || rt.plugins.db != m.db {
				return plugins.ErrCommand
			}
			return nil
		}
	}
	return ErrBusy
}

func (m *Manager) servePluginReload(w http.ResponseWriter, r *http.Request, i *managed, cmd plugins.Command) {
	if !i.mu.TryRLock() {
		writeError(w, ErrBusy)
		return
	}
	rt := i.runtime
	i.mu.RUnlock()
	if rt == nil {
		writeError(w, plugins.ErrCommand)
		return
	}
	guard := func() (func(), error) {
		if !i.op.TryLock() {
			return nil, ErrBusy
		}
		if err := m.checkReload(r, i, rt); err != nil {
			i.op.Unlock()
			return nil, err
		}
		return i.op.Unlock, nil
	}
	if err := rt.reloadApproved(r.Context(), cmd.ID, cmd.Revision, guard); err != nil {
		switch {
		case errors.Is(err, errReloadUnauthorized):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]string{"error": "unauthorized"})
		case errors.Is(err, ErrBusy), errors.Is(err, plugins.ErrConflict):
			writeError(w, ErrBusy)
		case errors.Is(err, ErrClosing):
			writeError(w, ErrClosing)
		case errors.Is(err, ErrDeleting):
			writeError(w, ErrDeleting)
		case errors.Is(err, plugins.ErrCommand):
			writeError(w, plugins.ErrCommand)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]string{"error": "plugin reload failed"})
		}
		return
	}

	if statuses := rt.plugins.reloadStatuses(r.Context(), guard); statuses != nil {
		writeJSON(w, map[string]any{"plugins": statuses})
		return
	}
	// Publication is irreversible even when the response cannot be assembled.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	writeJSON(w, map[string]string{"error": "plugin reloaded; refresh to read current status", "state": "reloaded"})
}

// Include commits made during preparation, without keeping stop or revocation
// waiting for SQL. Never combine stale SQL with a new administrative state.
func (p *pluginSet) reloadStatuses(ctx context.Context, guard reloadGuard) []pluginStatus {
	changes := p.changes.Load()
	entries, err := plugins.Read(ctx, p.db, p.instance)
	if err != nil {
		return nil
	}
	unlock, err := p.lockReload(guard)
	if err != nil {
		return nil
	}
	defer unlock()
	if p.changes.Load() != changes || p.stopped {
		return nil
	}
	return p.statuses(entries)
}
