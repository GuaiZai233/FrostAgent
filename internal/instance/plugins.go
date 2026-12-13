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
	mu            sync.Mutex
	db            *storage.DB
	instance, dir string
	stopped       bool
	live          map[string]*pluginpoc.Runtime
	failures      map[string]string
}

var pluginGeneration atomic.Uint64

func newPluginSet(h runtimeHost) pluginSet {
	return pluginSet{db: h.db, instance: h.instanceID, dir: h.dir, live: make(map[string]*pluginpoc.Runtime), failures: make(map[string]string)}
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
	for id := range p.live {
		p.retire(id)
	}
}

func (p *pluginSet) retire(id string) {
	if live := p.live[id]; live != nil {
		delete(p.live, id)
		// Close revokes authority and cancels the in-flight VM even when
		// Cordis disposal itself fails. Never replay the invocation.
		if live.Close() != nil {
			p.failures[id] = "plugin disposal failed"
		}
	}
}

// The cache has no authority. Never execute or deserialize files from it.
// Fixed IDs were authenticated before this operation; confine every write
// to the instance root and refuse pre-existing links even within that root.
func pluginCache(dir, id string, remove bool) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	path := filepath.Join("plugins", id)
	for _, part := range []string{"plugins", path} {
		info, err := root.Lstat(part)
		if os.IsNotExist(err) {
			if remove {
				return nil
			}
			if err := root.Mkdir(part, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return plugins.ErrCommand
		}
	}
	if remove {
		return root.RemoveAll(path)
	}
	return nil
}

func (p *pluginSet) prepare(ctx context.Context, r *Runtime, entry *plugins.Entry) (*atomic.Bool, error) {
	pkg, err := entry.Activation()
	if err != nil {
		return nil, err
	}
	if err := pluginCache(p.dir, pkg.ID(), false); err != nil {
		return nil, err
	}
	registry, resolve := r.Engine.PluginHost()
	life := r.Scope.Context()
	ready := new(atomic.Bool)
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
			return entry.Increment(commit, p.db, p.instance, s.Session)
		},
	}
	live, err := pluginpoc.StartVerified(ctx, registry, pkg, cfg)
	if err != nil {
		return nil, err
	}
	p.live[pkg.ID()] = live
	return ready, nil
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
		delete(p.failures, cmd.ID)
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
		if err != nil || json.Unmarshal(body, &cmd, json.RejectUnknownMembers(true)) != nil || cmd.Action == "" {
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
	statuses := make([]plugins.Status, 0, len(entries))
	for _, entry := range entries {
		s := entry.Status()
		s.Active = p.live[s.ID] != nil
		if s.Error == "" {
			s.Error = p.failures[s.ID]
		}
		statuses = append(statuses, s)
	}
	writeJSON(w, map[string]any{"plugins": statuses})
}
