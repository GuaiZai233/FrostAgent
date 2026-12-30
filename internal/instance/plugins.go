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
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// The manager serializes administrative mutations with instance replacement,
// backup and removal. The set lock also covers independent activation/stop.
// Execution never takes either lock: retirement waits for the exact VM gate.
type pluginSet struct {
	// SQL approvals and VM projections only. The instance lifecycle owns
	// activation, generation identity, cancellation and disposal.
	lifecycle             *pluginlife.Manager
	runtime               *Runtime
	failedStarts          []func() error // rejected initial rollbacks, guarded by failedMu
	mu                    sync.Mutex
	failedMu              sync.Mutex
	retired               []func() error // deferred lifecycle drains, guarded by mu
	afterCleanup          []func()       // metadata registrations waiting on retired cleanup, guarded by mu
	db                    *storage.DB
	instance, dir, prefix string
	stopped               bool
	live                  map[string]*managedPlugin
	preparing             map[string]*reloadReservation
	changes               atomic.Uint64 // detect administrative writes during an unlocked status read
	failures              map[string]string
	stopping              atomic.Bool
	activeRelease         *releaseToken                   // guarded by mu, host lock section owning failedStarts
	activationHook        func(*pluginlife.Run)           // test seam: real activation paused before persistence
	failedStartHook       func(func() error) func() error // test seam: observe rejected initial rollback
	preparePublishHook    func()                          // test seam: replacement reached adapter publication preparation
	reloadCleanupHook     func()                          // test seam: reload reached deferred reservation release
}

// releaseToken marks the point where the host management locks that admitted a
// rejected start have both been released. A cleanup callback that arrives
// afterwards must dispose immediately instead of waiting for another request or
// shutdown to flush the queue.
type releaseToken struct {
	released bool // guarded by pluginSet.failedMu
}

type hostReleaseKey struct{}

func withHostRelease(ctx context.Context, token *releaseToken) context.Context {
	return context.WithValue(ctx, hostReleaseKey{}, token)
}

func hostReleaseFrom(ctx context.Context) *releaseToken {
	token, _ := ctx.Value(hostReleaseKey{}).(*releaseToken)
	return token
}

func (p *pluginSet) deferFailedStart(dispose func() error, token *releaseToken) bool {
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	if p.stopping.Load() || (token != nil && token.released) {
		return false
	}
	p.failedStarts = append(p.failedStarts, dispose)
	return true
}

func (p *pluginSet) takeFailedStarts() []func() error {
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	closes := p.failedStarts
	p.failedStarts = nil
	return closes
}

func (p *pluginSet) releaseFailedStarts(token *releaseToken) []func() error {
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	if token != nil {
		token.released = true
	}
	closes := p.failedStarts
	p.failedStarts = nil
	return closes
}

func newPluginSet(h runtimeHost) pluginSet {
	return pluginSet{
		db: h.db, instance: h.instanceID, dir: h.dir, prefix: h.prefix,
		live: make(map[string]*managedPlugin), preparing: make(map[string]*reloadReservation), failures: make(map[string]string),
	}
}

// A failed save has already unbound its preflight tools. Pin rejected VMs
// through shutdown, releasing the set and management locks before running JS.
// Lifecycle drains queued by normal retirement use the same path so cleanup
// callbacks may safely reenter plugin management.
func (p *pluginSet) unlockStarts(r *Runtime, unlock func()) {
	token := p.activeRelease
	p.activeRelease = nil
	retired := p.retired
	p.retired = nil
	actions := p.afterCleanup
	p.afterCleanup = nil
	p.mu.Unlock()
	if unlock != nil {
		unlock()
	}
	// Mark the host operation released only after both management locks are
	// gone, then collect starts that raced the unlock. Later callbacks observe
	// released and dispose directly on their cleanup goroutine.
	closes := p.releaseFailedStarts(token)
	if len(retired) == 0 && len(closes) == 0 && len(actions) == 0 {
		return
	}
	var done func()
	ok := false
	if r != nil {
		done, ok = r.Scope.Enter()
	} else {
		done = func() {}
	}
	cleanup := func() {
		defer done()
		p.runDeferredCleanups(r, retired, closes, actions)
	}
	if unlock == nil && ok {
		// StartBackground can run inside an outer instance operation. It must
		// return without waiting for a rejected VM to stop.
		go cleanup()
		return
	}
	cleanup()
}

func (p *pluginSet) warnCleanup(r *Runtime, message string) {
	if r != nil && r.Scope != nil {
		r.Scope.Log().Warn(logs.SYSTEM, message)
		return
	}
	if p.runtime != nil && p.runtime.Scope != nil {
		p.runtime.Scope.Log().Warn(logs.SYSTEM, message)
	}
}

type deferredCleanupKey struct{}

func deferRetiredCleanup(ctx context.Context) bool {
	deferred, _ := ctx.Value(deferredCleanupKey{}).(bool)
	return deferred
}

// Direct callers hold the set lock across change. Drain retired generations
// outside that lock so reentrant management can proceed; failedStarts stay for
// the caller's unlock boundary and are never closed while holding the lock.
func (p *pluginSet) flushRetiredLocked(r *Runtime) {
	for {
		retired := p.retired
		p.retired = nil
		actions := p.afterCleanup
		p.afterCleanup = nil
		if len(retired) == 0 && len(actions) == 0 {
			return
		}
		p.mu.Unlock()
		for _, cleanup := range retired {
			if err := closeResource(cleanup); err != nil {
				p.warnCleanup(r, "插件实例清理失败")
			}
		}
		for _, action := range actions {
			action()
		}
		p.mu.Lock()
	}
}

func (p *pluginSet) runDeferredCleanups(r *Runtime, retired, closes []func() error, actions []func()) {
	for {
		for _, cleanup := range retired {
			if err := closeResource(cleanup); err != nil {
				p.warnCleanup(r, "插件实例清理失败")
			}
		}
		for _, closeCandidate := range closes {
			if err := closeResource(closeCandidate); err != nil {
				p.warnCleanup(r, "未发布插件实例清理失败")
			}
		}
		p.mu.Lock()
		retired = p.retired
		p.retired = nil
		closes = p.takeFailedStarts()
		p.mu.Unlock()
		if len(retired) != 0 || len(closes) != 0 {
			continue
		}
		for _, action := range actions {
			action()
		}
		actions = nil
		p.mu.Lock()
		retired = p.retired
		p.retired = nil
		actions = p.afterCleanup
		p.afterCleanup = nil
		p.mu.Unlock()
		closes = p.takeFailedStarts()
		if len(retired) == 0 && len(closes) == 0 && len(actions) == 0 {
			return
		}
	}
}

func (p *pluginSet) initialize(r *Runtime, managed bool) {
	if !managed && r.Engine == nil && r.stickers == nil {
		return
	}
	// Native sticker mode follows durable intent even without a package VM.
	// Only an explicitly selected package runtime may register generations.
	p.runtime = r
	if managed {
		p.lifecycle = r.assembly.lifecycle
	}
	p.initializeSticker(r)
}

// These bindings are immutable after assembly. A host-only runtime never
// initializes its package set; offline administration can still revoke grants.
func (p *pluginSet) boundTo(r *Runtime) bool {
	return r != nil && p.runtime == r && r.Scope != nil && p.instance == r.Scope.InstanceID() &&
		r.assembly != nil && r.assembly.scope == r.Scope && p.lifecycle != nil && p.lifecycle == r.assembly.lifecycle
}

func (p *pluginSet) start(r *Runtime) {
	if !p.boundTo(r) {
		return
	}
	p.mu.Lock()
	defer p.unlockStarts(r, nil)
	if p.stopped || p.db == nil {
		return
	}
	ctx := r.Scope.Context()
	entries, err := plugins.Read(ctx, p.db, p.instance)
	if err != nil {
		r.Scope.Log().Warn(logs.SYSTEM, "无法读取插件状态，跳过插件启动")
		return
	}
	token := &releaseToken{}
	p.activeRelease = token
	ctx = withHostRelease(ctx, token)
	reconcile := false
	type pendingStart struct {
		id    string
		ready *atomic.Bool
		live  *managedPlugin
	}
	var starts []pendingStart
	for _, entry := range entries {
		s := entry.Status()
		if s.Installed && !s.Enabled && s.Error == "" {
			p.trackDisabled(r, entry)
		}
		if !s.Enabled || s.Error != "" {
			continue
		}
		ready := new(atomic.Bool)
		failure, activateErr := p.activate(ctx, r, &entry, ready)
		if activateErr != nil {
			p.failures[s.ID] = failure
			continue
		}
		live := p.live[s.ID]
		if live == nil {
			// Waiting for a dependency that might be activated later in this loop.
			reconcile = true
			continue
		}
		if live.run.Context().Err() != nil {
			p.retire(s.ID)
			continue
		}
		starts = append(starts, pendingStart{id: s.ID, ready: ready, live: live})
	}
	// Keep every generation held until the whole batch is registered. Otherwise
	// the next Register reconciles waiting dependents while this loop still owns
	// the host lock, and a failing dependent's rollback cannot reenter it.
	for _, start := range starts {
		if start.live.run.Context().Err() != nil {
			p.retire(start.id)
			continue
		}
		start.ready.Store(true)
		if err := start.live.run.ReleasePending(); err != nil {
			start.ready.Store(false)
			paused := start.live.run.Context().Err() != nil
			p.retire(start.id)
			if !paused || !errors.Is(err, pluginlife.ErrRetired) {
				p.failures[start.id] = pluginLabel(start.id) + " activation failed"
			}
			continue
		}
		reconcile = true
	}
	if reconcile && p.lifecycle != nil {
		lifecycle := p.lifecycle
		p.afterCleanup = append(p.afterCleanup, lifecycle.Reconcile)
	}
}

func (p *pluginSet) stop() {
	// Late rejected-start callbacks from asynchronous lifecycle drains run
	// their VM close directly once shutdown starts, instead of racing a queue
	// that stop may already have taken.
	p.stopping.Store(true)
	p.mu.Lock()
	p.stopped = true
	// Retire host-owned service callbacks before waiting on other VMs.
	for id, live := range p.live {
		if _, ok := live.pluginRuntime.(pluginAdmission); ok {
			p.retire(id)
		}
	}
	for id := range p.live {
		p.retire(id)
	}
	retired := p.retired
	p.retired = nil
	actions := p.afterCleanup
	p.afterCleanup = nil
	closes := p.takeFailedStarts()
	p.mu.Unlock()
	if len(retired) != 0 || len(closes) != 0 || len(actions) != 0 {
		p.runDeferredCleanups(p.runtime, retired, closes, actions)
	}
}

// Retain disabled metadata, never an earlier grant. Activation still requires
// a fresh enabled Entry and an exact byte-for-byte approval.
func (p *pluginSet) trackDisabled(r *Runtime, entry plugins.Entry) {
	if p.lifecycle != nil && !p.stopped {
		_ = p.lifecycle.Register(r.Scope.Lifetime(), p.definition(r, entry, &entry, nil, nil), false)
	}
}

type reloadReservation struct {
	cancel context.CancelFunc
}

func (p *pluginSet) retire(id string) {
	// Cancel and unbind the exact in-flight reload reservation before the
	// generation disappears. Its deferred identity-checked release must not
	// keep a newly enabled generation's reservation blocked or delete it.
	if reservation := p.preparing[id]; reservation != nil {
		delete(p.preparing, id)
		reservation.cancel()
	}
	if p.lifecycle == nil {
		return
	}
	if live := p.live[id]; live != nil {
		delete(p.live, id)
		if host, ok := live.pluginRuntime.(pluginAdmission); ok {
			host.deactivate()
		}
		// Fail may have detached this generation and still be draining a
		// dependent. Release its exact registrations before reusing the ID or
		// restoring native aliases, without joining callbacks under this lock.
		live.UnregisterTools()
	}
	if status, ok := p.lifecycle.Status(id); ok && status.Source != pluginlife.Native {
		cleanup, err := p.lifecycle.RemoveDeferred(id)
		if err != nil {
			p.failures[id] = pluginLabel(id) + " disposal failed"
		} else {
			p.retired = append(p.retired, cleanup)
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

type pluginRuntime interface {
	UnregisterTools()
	Close() error
	Resources() *pluginpoc.Resources
}

// A host adapter can have a separate admission gate for business callbacks
// that must be revoked before removing the live provider from its service.
type pluginAdmission interface {
	admitted() bool
	valid() bool
	deactivate()
}

// The immutable approval can be read during candidate construction. The
// mutable SQL cursor is handed off under the retiring VM's commit gate, so
// increments during preparation are never lost or overwritten by a stale CAS.
type managedPlugin struct {
	run *pluginlife.Run
	pluginRuntime
	approval plugins.Entry
	counter  *plugins.Entry
}

func (p *managedPlugin) active() bool {
	host, ok := p.pluginRuntime.(pluginAdmission)
	return p.run.Active() && (!ok || host.admitted())
}

func (p *managedPlugin) valid() bool {
	host, ok := p.pluginRuntime.(pluginAdmission)
	return p.run.Active() && (!ok || host.valid())
}

type pluginCandidate struct {
	approval       plugins.Entry
	counter        *plugins.Entry
	preparePublish func(context.Context, pluginRuntime) (func(), func(context.Context, pluginRuntime) (pluginRuntime, error), error)
	close          func() error
}

// One immutable approval produces successive generations. Reload rechecks
// the durable revision first, then prepares outside the management lock. The
// mutable counter is handed off under the VM commit gate, never copied back.
func (p *pluginSet) definition(r *Runtime, entry plugins.Entry, counter *plugins.Entry, ready *atomic.Bool, token *releaseToken) pluginlife.Definition {
	s := entry.Status()
	failedStartHook := p.failedStartHook
	// Only first activation runs inside start/change. Reload prepares without
	// either host lock, and CommitLocked releases both before run cleanup.
	initial := true
	return pluginlife.Definition{ID: s.ID, Source: pluginlife.Source(s.Source), Version: s.Version, Activate: func(ctx context.Context, run *pluginlife.Run) error {
		first := initial
		initial = false // the lifecycle serializes activation per definition
		if ready != nil && !ready.Load() {
			if err := run.Hold(); err != nil {
				return err
			}
		}
		candidate, err := p.prepare(ctx, r, entry, counter, ready, run)
		if err != nil {
			return err
		}
		var live pluginRuntime
		run.Own(func() error {
			dispose := candidate.close
			if live != nil {
				dispose = live.Close
			}
			if first && (live == nil || ready != nil && !ready.Load()) {
				if failedStartHook != nil {
					dispose = failedStartHook(dispose)
				}
				if p.deferFailedStart(dispose, token) {
					return nil
				}
				return dispose()
			}
			return dispose()
		})
		// The host can consume per-generation resource snapshots as an ordinary
		// service. Nothing here adds a JS capability or exposes a session handle.
		if err := run.Provide("resources", func(context.Context, any) (any, error) {
			if ready != nil && !ready.Load() {
				return nil, pluginpoc.ErrDenied
			}
			return live.Resources(), nil
		}); err != nil {
			return err
		}
		if candidate.preparePublish != nil {
			if err := run.StagePrepared(func(ctx context.Context, prior *pluginlife.Run) (func(), func(context.Context, *pluginlife.Run) error, error) {
				old := p.live[s.ID]
				var previous pluginRuntime
				if old != nil {
					if old.run != prior {
						return nil, nil, plugins.ErrConflict
					}
					previous = old.pluginRuntime
				} else if prior != nil {
					return nil, nil, plugins.ErrConflict
				}
				if p.preparePublishHook != nil {
					p.preparePublishHook()
				}
				release, commit, err := candidate.preparePublish(ctx, previous)
				if err != nil {
					if s.ID == plugins.Sticker {
						return nil, nil, errors.New("sticker registration failed")
					}
					return nil, nil, err
				}
				return release, func(ctx context.Context, _ *pluginlife.Run) error {
					published, err := commit(ctx, previous)
					if err != nil {
						if s.ID == plugins.Sticker {
							return errors.New("sticker registration failed")
						}
						return err
					}
					live = published
					p.live[s.ID] = &managedPlugin{run: run, pluginRuntime: live, approval: candidate.approval, counter: candidate.counter}
					return nil
				}, nil
			}, r.finishReplacement); err != nil {
				return err
			}
			if p.activationHook != nil {
				p.activationHook(run)
			}
			return nil
		}
		return plugins.ErrConflict
	}}
}

func pluginLabel(id string) string {
	if id == plugins.Sticker {
		return "sticker"
	}
	return "plugin"
}

// activate returns a status message without exposing VM or SQL details. A nil
// ready gate means the approval is already durable.
func (p *pluginSet) activate(ctx context.Context, r *Runtime, entry *plugins.Entry, ready *atomic.Bool) (string, error) {
	id := entry.Status().ID
	if err := pluginCache(p.dir, id, false); err != nil {
		if id == plugins.Sticker {
			return "sticker activation unavailable", err
		}
		return "plugin activation failed", err
	}
	err := p.lifecycle.Register(ctx, p.definition(r, *entry, entry, ready, hostReleaseFrom(ctx)), true)
	if err != nil {
		// A failed start cannot become an implicit retry after an unrelated
		// service change. The durable approval remains the source of intent.
		// A preflight interrupted by storage pause must not leave false intent
		// in the graph before the approval has been saved.
		if ready != nil {
			if status, ok := p.lifecycle.Status(id); ok && status.State != pluginlife.Active {
				_ = p.lifecycle.Remove(id)
			}
		}
		if id == plugins.Sticker {
			switch err.Error() {
			case "sticker activation unavailable", "sticker registration failed", "sticker runtime unavailable", "sticker disposal failed":
				return err.Error(), err
			default:
				return "sticker activation unavailable", err
			}
		}
		return "plugin activation failed", err
	}
	return "", nil
}

func (p *pluginSet) prepare(ctx context.Context, r *Runtime, entry plugins.Entry, counter *plugins.Entry, ready *atomic.Bool, run *pluginlife.Run) (pluginCandidate, error) {
	if !p.boundTo(r) || !p.lifecycle.OwnsRun(run) {
		return pluginCandidate{}, pluginpoc.ErrDenied
	}
	s := entry.Status()
	pkg, err := entry.Activation()
	if s.ID == plugins.Sticker {
		if err != nil {
			return pluginCandidate{}, errors.New("sticker activation unavailable")
		}
		adapter, err := p.prepareSticker(ctx, r, entry, pkg, run)
		if err != nil {
			return pluginCandidate{}, err
		}
		return pluginCandidate{
			approval: entry, close: adapter.Close,
			preparePublish: func(ctx context.Context, prior pluginRuntime) (func(), func(context.Context, pluginRuntime) (pluginRuntime, error), error) {
				release, commit, err := adapter.preparePublish(ctx, prior)
				if err != nil {
					return nil, nil, err
				}
				return release, func(ctx context.Context, _ pluginRuntime) (pluginRuntime, error) {
					return commit(ctx)
				}, nil
			},
		}, nil
	}
	if err != nil {
		return pluginCandidate{}, err
	}
	assembly, life := r.assembly, run.Context()
	cfg := pluginpoc.Managed{
		Config: pluginpoc.Config{Instance: p.instance, Generation: run.Generation, Resolve: func(ctx context.Context) (pluginpoc.Scope, bool) {
			turn, ok := assembly.foregroundTurn(ctx)
			return pluginpoc.Scope{Instance: turn.instance, Actor: turn.actor, Session: turn.session, Epoch: turn.epoch}, ok && life.Err() == nil
		}},
		GrantsForPackage: s.Grants,
		RuntimeFault:     run.Fail,
		ToolEnabled:      assembly.toolEnabled,
		Allowed:          func(s pluginpoc.Scope) bool { return (ready == nil || ready.Load()) && entry.Allows(s.Session) },
		Count: func(ctx context.Context, s pluginpoc.Scope) (string, error) {
			commit, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(life, cancel)
			defer stop()
			if life.Err() != nil {
				cancel()
			}
			if commit.Err() != nil || life.Err() != nil {
				return "", pluginpoc.ErrDenied
			}
			value, err := counter.Increment(commit, p.db, p.instance, s.Session)
			if err != nil {
				// Revocation cancellation is a safe host outcome. Other storage
				// failures stay internal; the tool boundary redacts them.
				if cause := commit.Err(); cause != nil {
					return "", cause
				}
				if cause := life.Err(); cause != nil {
					return "", cause
				}
				return "", err
			}
			return value, nil
		},
	}
	adapter, err := pluginpoc.PrepareVerified(ctx, assembly.tools, pkg, cfg)
	if err != nil {
		return pluginCandidate{}, err
	}
	return pluginCandidate{
		approval: entry, counter: counter, close: adapter.Close,
		preparePublish: func(ctx context.Context, prior pluginRuntime) (func(), func(context.Context, pluginRuntime) (pluginRuntime, error), error) {
			var old *pluginpoc.Runtime
			if prior != nil {
				var ok bool
				old, ok = prior.(*pluginpoc.Runtime)
				if !ok {
					return nil, nil, pluginpoc.ErrDenied
				}
			}
			publication, err := adapter.PreparePublish(ctx, old)
			if err != nil {
				return nil, nil, err
			}
			return publication.Release, func(ctx context.Context, _ pluginRuntime) (pluginRuntime, error) {
				live, err := publication.Commit(ctx)
				if err != nil {
					return nil, err
				}
				return live, nil
			}, nil
		},
	}, nil
}

// change holds the set lock. Re-read after draining so an already committed
// counter increment can never be overwritten by an administrative snapshot.
func (p *pluginSet) change(ctx context.Context, r *Runtime, entries []plugins.Entry, cmd plugins.Command) error {
	if !deferRetiredCleanup(ctx) {
		defer p.flushRetiredLocked(r)
	}
	for idx, entry := range entries {
		if entry.Status().ID != cmd.ID {
			continue
		}
		next, err := entry.Change(cmd)
		if err != nil {
			return err
		}
		if (cmd.Action == "enable" || cmd.Action == "disable") && p.lifecycle != nil && p.lifecycle.Removing(cmd.ID) {
			// The retired graph slot still owns this ID until deferred rollback
			// cleanup releases its tombstone. Reject before clearing failures or
			// touching SQL so a racing enable/disable cannot resurrect or rewrite
			// the retiring generation's durable state.
			return plugins.ErrConflict
		}
		defer p.changes.Add(1)
		delete(p.failures, cmd.ID)
		stickerProvider := cmd.ID == plugins.Sticker
		if live := p.live[cmd.ID]; live != nil && live.counter != nil {
			p.retire(cmd.ID)
			// Wait for an already admitted count commit without running VM
			// cleanup. The retirement cleanup stays deferred until the host
			// releases both management locks, so dependent Own callbacks can
			// reenter management without self-deadlock.
			if waiter, ok := live.pluginRuntime.(interface{ WaitCommit() }); ok {
				waiter.WaitCommit()
			}
			fresh, err := plugins.Read(ctx, p.db, p.instance)
			if err != nil {
				return err
			}
			next, err = fresh[idx].Change(cmd)
			if err != nil {
				return err
			}
		}
		if cmd.Action == "install" || cmd.Action == "upgrade" {
			// Check the cache before retiring a provider without a SQL cursor.
			if err := pluginCache(p.dir, cmd.ID, false); err != nil {
				return err
			}
		}
		p.retire(cmd.ID)
		// Demo registrations may precede the save, but their calls may not.
		// Sticker activation must wait until the opt-in is durable.
		var ready atomic.Bool
		var preflight *managedPlugin
		if cmd.Action == "enable" && !stickerProvider && p.lifecycle != nil && r != nil && !p.stopped && r.Scope.Context().Err() == nil {
			// A replacement must not race its own retired generation's tombstone.
			p.flushRetiredLocked(r)
			if _, err := p.activate(ctx, r, &next, &ready); err != nil {
				return err
			}
			// A storage pause can cancel the lifetime after the scope check.
			// Register then records intent without reserving a run. Drop that
			// slot before saving, just as for an already paused instance.
			preflight = p.live[cmd.ID]
			if preflight == nil {
				p.retire(cmd.ID)
			}
		}
		if err := next.Save(ctx, p.db, p.instance); err != nil {
			p.retire(cmd.ID)
			p.failures[cmd.ID] = pluginLabel(cmd.ID) + " update failed; reload and retry"
			return err
		}
		purgeOnUninstall := cmd.Action == "uninstall" && cmd.DeleteData
		if purgeOnUninstall || cmd.Action == "purge" {
			if err := pluginbackup.PurgeOwnerData(context.Background(), p.db, p.instance, p.dir, cmd.ID); err != nil {
				p.failures[cmd.ID] = "plugin data purge failed; retry purge"
				return err
			}
		}

		if s := next.Status(); s.Installed && !s.Enabled && s.Error == "" && r != nil {
			entry := next
			p.afterCleanup = append(p.afterCleanup, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.stopped || p.lifecycle == nil || p.db == nil || r.Scope.Lifetime().Err() != nil {
					return
				}
				// Re-read the durable approval under the set lock: an unrelated
				// uninstall or reinstall with a newer revision must not be
				// resurrected by this older disabled metadata registration.
				fresh, err := plugins.Read(r.Scope.Lifetime(), p.db, p.instance)
				if err != nil {
					return
				}
				wanted := entry.Status()
				for _, candidate := range fresh {
					status := candidate.Status()
					if status.ID != wanted.ID {
						continue
					}
					if status.Installed && !status.Enabled && status.Error == "" && status.Revision == wanted.Revision {
						p.trackDisabled(r, candidate)
					}
					return
				}
			})
		}
		if preflight != nil {
			// The set lock pins this exact generation across Save. A pause
			// during the write revokes its lifetime, not the durable intent.
			if preflight.run.Context().Err() != nil {
				p.retire(cmd.ID)
				return nil
			}
			ready.Store(true)
			if err := preflight.run.ReleasePending(); err != nil {
				ready.Store(false)
				paused := preflight.run.Context().Err() != nil
				p.retire(cmd.ID)
				if !paused || !errors.Is(err, pluginlife.ErrRetired) {
					return err
				}
			} else {
				lifecycle := p.lifecycle
				// Dependent activation may synchronously run cleanup that
				// reenters plugin management. Reconcile only after the host
				// releases the set and instance operation locks.
				p.afterCleanup = append(p.afterCleanup, lifecycle.Reconcile)
			}
		}
		if cmd.Action == "uninstall" || cmd.Action == "purge" {
			if pluginCache(p.dir, cmd.ID, true) != nil {
				p.failures[cmd.ID] = "cache cleanup failed"
			}
		}
		if stickerProvider && r != nil && !p.stopped && r.Scope.Context().Err() == nil {
			if cmd.Action == "enable" {
				p.flushRetiredLocked(r)
				disableStickers(r)
				if p.lifecycle == nil {
					return nil
				}
				var ready atomic.Bool
				if failure, err := p.activate(ctx, r, &next, &ready); err != nil {
					p.failures[plugins.Sticker] = failure
					return nil
				}
				preflight := p.live[plugins.Sticker]
				if preflight == nil || preflight.run.Context().Err() != nil {
					p.retire(plugins.Sticker)
					return nil
				}
				ready.Store(true)
				if err := preflight.run.ReleasePending(); err != nil {
					ready.Store(false)
					paused := preflight.run.Context().Err() != nil
					p.retire(plugins.Sticker)
					if !paused || !errors.Is(err, pluginlife.ErrRetired) {
						p.failures[plugins.Sticker] = "sticker activation unavailable"
					}
					return nil
				}
				lifecycle := p.lifecycle
				// Dependent activation may synchronously run cleanup that
				// reenters plugin management. Reconcile only after the host
				// releases the set and instance operation locks.
				p.afterCleanup = append(p.afterCleanup, lifecycle.Reconcile)
				return nil
			}
			return p.applyStickerMode(ctx, r, &next, cmd.Action)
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
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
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
	// A storage pause may prevent reservation. Keep the initialized set for
	// status and durable intent, including errors from a failed approval save.
	if rt != nil && rt.plugins.runtime == rt && rt.plugins.instance == id {
		p = &rt.plugins
	} else {
		// Revocation and removal work even without a managed package runtime.
		rt = nil
		offline := newPluginSet(runtimeHost{dir: m.dir(id), instanceID: id, db: m.db})
		p = &offline
	}
	p.mu.Lock()
	hostUnlock := unlock
	unlock = nil // ownership transferred to unlockStarts
	token := &releaseToken{}
	p.activeRelease = token
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		p.unlockStarts(rt, hostUnlock)
	}
	defer func() {
		if !released {
			released = true
			p.unlockStarts(rt, hostUnlock)
		}
	}()
	entries, err := plugins.Read(r.Context(), m.db, id)
	if err == nil && r.Method == http.MethodPost {
		ctx := context.WithValue(r.Context(), deferredCleanupKey{}, true)
		ctx = withHostRelease(ctx, token)
		err = p.change(ctx, rt, entries, cmd)
		if err == nil {
			entries, err = plugins.Read(r.Context(), m.db, id)
		}
	}
	if err != nil {
		// Revoke and flow deferred rollback cleanups before reporting a failed
		// command too, so neither success nor failure is written under host locks.
		release()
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
	// Snapshot the exact state under the set lock, then release both host
	// management locks and wait for deferred rollback cleanups before the first
	// successful response byte is written.
	body, encodeErr := json.Marshal(map[string]any{"plugins": p.statuses(entries)})
	release()
	if encodeErr != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]string{"error": "plugin operation failed; reload before retrying"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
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
		if live := p.live[s.ID]; live != nil {
			s.Active = live.active()
			if state, ok := p.lifecycle.Status(s.ID); ok && state.State == pluginlife.Failed && s.Error == "" {
				s.Error = pluginLabel(s.ID) + " runtime failed"
			}
			if s.Active && s.Error == "" && live.valid() && live.approval.SameApproval(entry) {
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
			if !info.Enabled || rt == nil || !rt.plugins.boundTo(rt) || rt.plugins.instance != i.id || rt.plugins.db != m.db {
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
