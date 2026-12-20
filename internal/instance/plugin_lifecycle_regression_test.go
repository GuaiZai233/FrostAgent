//go:build plugins

package instance

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func installEchoPlugin(t *testing.T, a pluginAdmin, artifact string) plugins.Status {
	t.Helper()
	if artifact == "" {
		a.action("install")
	} else {
		a.do(map[string]any{"action": "install", "artifact": artifact}, 200)
	}
	a.grant(plugins.Echo)
	return a.action("enable")
}

func addReentrantConsumer(t *testing.T, graph *pluginlife.Manager, provider string, onCleanup func() error) {
	t.Helper()
	definition := pluginlife.Definition{
		ID: "reentry-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: provider, Name: "resources"}},
		Activate: func(context.Context, *pluginlife.Run) error {
			return nil
		},
	}
	if onCleanup != nil {
		definition.Activate = func(_ context.Context, r *pluginlife.Run) error {
			return r.Own(onCleanup)
		}
	}
	if err := graph.Register(t.Context(), definition, true); err != nil {
		t.Fatal(err)
	}
}

func TestPluginCleanupReentersManagementWithoutHoldingLocks(t *testing.T) {
	for _, action := range []string{"disable", "uninstall", "stop"} {
		t.Run(action, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "cleanup-reentry").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[id].runtime
			provider := pluginAdmin{t, m, id, plugins.Bundled}
			installEchoPlugin(t, provider, "")
			other := pluginAdmin{t, m, id, plugins.Local}
			other.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
			other.grant(plugins.Echo, plugins.Count)
			other.action("enable")
			otherBefore := other.status(nil, 200)
			var otherOld *managedPlugin
			func() {
				rt.plugins.mu.Lock()
				defer rt.plugins.mu.Unlock()
				otherOld = rt.plugins.live[other.id]
			}()
			var reentryErr error
			callbackDone := make(chan struct{})
			addReentrantConsumer(t, rt.assembly.lifecycle, provider.id, func() error {
				reentryErr = rt.reloadPlugin(t.Context(), other.id)
				close(callbackDone)
				return nil
			})
			providerCard := provider.do(nil, 200)
			result := make(chan error, 1)
			go func() {
				if action == "stop" {
					result <- m.Enable(id, false)
					return
				}
				raw, err := json.Marshal(map[string]any{"id": provider.id, "action": action, "revision": providerCard.Revision})
				if err != nil {
					result <- err
					return
				}
				w := provider.post(managementauth.WithLocalAdmin(t.Context()), string(raw), "")
				if w.Code != 200 {
					result <- errors.New("plugin action failed with status " + w.Body.String())
					return
				}
				result <- nil
			}()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("management cleanup deadlocked")
			}
			select {
			case <-callbackDone:
			default:
				t.Fatal("dependent cleanup callback did not run")
			}
			if action == "stop" {
				if !errors.Is(reentryErr, plugins.ErrCommand) {
					t.Fatalf("stopped runtime accepted reentry: %v", reentryErr)
				}
				return
			}
			if reentryErr != nil {
				t.Fatalf("reentrant reload failed: %v", reentryErr)
			}
			after := other.status(nil, 200)
			if !after.Active || after.Revision != otherBefore.Revision {
				t.Fatalf("reloaded generation status: %+v", after)
			}
			rt.plugins.mu.Lock()
			otherNew := rt.plugins.live[other.id]
			rt.plugins.mu.Unlock()
			if otherNew == nil || otherNew == otherOld || !otherNew.run.Active() {
				t.Fatal("reentrant reload did not replace the target generation")
			}
			if action == "disable" {
				if status, ok := rt.assembly.lifecycle.Status(provider.id); ok && status.Enabled {
					t.Fatalf("disabled provider retained graph intent: %+v", status)
				}
			} else if _, ok := rt.assembly.lifecycle.Status(provider.id); ok {
				t.Fatal("uninstalled provider retained graph slot")
			}
		})
	}
}

type pauseFailSQL struct {
	storage.SQLConnection
	pause func()
	err   error
}

func (s pauseFailSQL) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	s.pause()
	return nil, s.err
}

func TestPluginStoragePauseSaveFailureLeavesNoFalseIntent(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "save-pause-fail").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	before := a.grant(plugins.Echo)
	original := p.db
	saveErr := errors.New("storage paused during approval save")
	var paused atomic.Bool
	p.db = &storage.DB{Backend: original.Backend, SQL: pauseFailSQL{
		SQLConnection: original.SQL,
		pause: func() {
			if paused.CompareAndSwap(false, true) {
				rt.Engine.PauseOnStorageError(saveErr)
			}
		},
		err: saveErr,
	}}
	defer func() { p.db = original }()
	a.do(map[string]any{"action": "enable"}, 500)
	if !paused.Load() {
		t.Fatal("save did not reach the paused storage barrier")
	}
	after := a.do(nil, 200)
	if after.Enabled || after.Active || after.Error == "" || after.Revision != before.Revision {
		t.Fatalf("failed save changed approval or hid the error: %+v", after)
	}
	if _, ok := p.lifecycle.Status(a.id); ok || p.live[a.id] != nil || len(p.failedStarts) != 0 || len(p.retired) != 0 {
		t.Fatalf("failed save retained slot, candidate or deferred cleanup: live=%v failed=%d retired=%d", p.live[a.id], len(p.failedStarts), len(p.retired))
	}
	if !errors.Is(rt.Scope.Context().Err(), context.Canceled) {
		t.Fatalf("storage pause did not cancel the runtime scope: %v", rt.Scope.Context().Err())
	}
	reg, _ := rt.Engine.PluginHost()
	_, snapshot := reg.Snapshot(t.Context(), nil)
	if snapshot.Has("plugin__bundled__echo") {
		t.Fatal("paused storage left the TS tool registered")
	}
	occupied := occupyPluginEcho(t, rt, a.id)
	occupied.Dispose()
}

func TestPluginReloadOldFaultReturnsConflict(t *testing.T) {
	t.Run("during-preparation", func(t *testing.T) {
		m := testManager(t)
		id := create(t, m, "fault-prepare").ID
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		a := pluginAdmin{t, m, id, plugins.Local}
		a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
		a.grant(plugins.Echo, plugins.Count)
		before := a.action("enable")
		rt := m.instances[id].runtime
		p := &rt.plugins
		old := p.live[a.id]
		tx, err := m.db.SQL.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		finished := make(chan int, 1)
		go func() { finished <- a.post(managementauth.WithLocalAdmin(t.Context()), reloadCommand(before), "").Code }()
		waitForGeneration(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.preparing[a.id] != nil
		})
		old.run.Fail(pluginpoc.ErrRuntime)
		if old.valid() {
			t.Fatal("failed generation still valid")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-finished:
			if code != 409 {
				t.Fatalf("reload after old fault returned %d, want 409", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reload did not finish")
		}
		p.mu.Lock()
		live := p.live[a.id]
		ref := p.preparing[a.id]
		p.mu.Unlock()
		if live != old || ref != nil {
			t.Fatalf("failed preparation published candidate or left reservation: live=%p old=%p ref=%v", live, old, ref)
		}
	})
	t.Run("before-commit", func(t *testing.T) {
		m := testManager(t)
		id := create(t, m, "fault-commit").ID
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		a := pluginAdmin{t, m, id, plugins.Bundled}
		installEchoPlugin(t, a, "")
		rt := m.instances[id].runtime
		p := &rt.plugins
		old := p.live[a.id]
		candidate, err := rt.assembly.lifecycle.Prepare(t.Context(), a.id, old.run.Generation)
		if err != nil {
			t.Fatal(err)
		}
		old.run.Fail(pluginpoc.ErrRuntime)
		if err := candidate.Commit(t.Context()); !errors.Is(err, pluginlife.ErrConflict) {
			t.Fatalf("commit after old fault: %v", err)
		}
		p.mu.Lock()
		live := p.live[a.id]
		p.mu.Unlock()
		if live != old || old.run.Active() {
			t.Fatal("candidate published after old generation faulted")
		}
	})
	t.Run("during-commit-gate", func(t *testing.T) {
		m := testManager(t)
		id := create(t, m, "fault-gate").ID
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		a := pluginAdmin{t, m, id, plugins.Local}
		a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
		a.grant(plugins.Echo, plugins.Count)
		before := a.action("enable")
		rt := m.instances[id].runtime
		p := &rt.plugins
		old := p.live[a.id]
		entered, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		defer releaseOnce()
		original := m.db.SQL
		m.db.SQL = &blockingSaveSQL{SQLConnection: original, entered: entered, release: release}
		defer func() { m.db.SQL = original }()
		reg, _ := rt.Engine.PluginHost()
		run := llm.RunContext{InstanceID: id, ActorUserID: "synthetic-actor", SessionID: "allowed"}
		ctx, snapshot := reg.Snapshot(llm.WithRunContext(t.Context(), run), nil)
		call, ok := snapshot.Bind(core.ToolCall{ID: "fault-count", Function: core.ToolCallFunction{Name: "plugin__localdemo__echo", Arguments: `{"text":"fixture-echo"}`}})
		if !ok {
			t.Fatal("missing count tool")
		}
		countDone := make(chan error, 1)
		go func() { _, err := call.Execute(ctx); countDone <- err }()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("old count commit did not block")
		}
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() { response <- a.post(managementauth.WithLocalAdmin(t.Context()), reloadCommand(before), "") }()
		deadline := time.Now().Add(5 * time.Second)
		for {
			p.mu.Lock()
			preparing := p.preparing[a.id] != nil
			p.mu.Unlock()
			if preparing {
				break
			}
			select {
			case w := <-response:
				t.Fatalf("reload returned before preparing: %d %s", w.Code, w.Body.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for preparing")
			}
			time.Sleep(5 * time.Millisecond)
		}
		waitForGoroutineStack(t, "pluginpoc.(*Candidate).PreparePublish")
		old.run.Fail(pluginpoc.ErrRuntime)
		releaseOnce()
		select {
		case err := <-countDone:
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, pluginpoc.ErrDenied) && err.Error() != "tool unavailable for this request" {
				t.Fatalf("old count failed unexpectedly: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("old count did not finish after fault")
		}
		select {
		case w := <-response:
			if w.Code != 409 {
				t.Fatalf("reload after old fault returned %d, want 409: %s", w.Code, w.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reload did not finish after fault")
		}
		p.mu.Lock()
		live := p.live[a.id]
		p.mu.Unlock()
		if live != old || old.valid() || snapshot.Available(t.Context(), "plugin__localdemo__echo") {
			t.Fatal("candidate published or old handle survived after fault")
		}
	})
}

func TestPluginPauseRevokesNativeAndTSGeneration(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "pause-generation").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	a.action("enable")
	var probe *pluginlife.Run
	cleaned := make(chan struct{})
	key := pluginlife.Key{Plugin: "pause-probe", Name: "value"}
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: key.Plugin, Version: "1", Source: pluginlife.Native,
		Activate: func(ctx context.Context, r *pluginlife.Run) error {
			probe = r
			r.Own(func() error { close(cleaned); return nil })
			return r.Provide(key.Name, func(context.Context, any) (any, error) { return "ok", nil })
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	var service pluginlife.Service
	if err := graph.Register(t.Context(), pluginlife.Definition{
		ID: "pause-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{key},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			service = r.Service(key)
			return nil
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	probeStatus, _ := graph.Status(key.Plugin)
	tsStatus, _ := graph.Status(a.id)
	if probeStatus.State != pluginlife.Active || tsStatus.State != pluginlife.Active || !service.Available() {
		t.Fatalf("pre-pause active state: %+v %+v avail=%t", probeStatus, tsStatus, service.Available())
	}
	rt.Engine.PauseOnStorageError(errors.New("fixture pause"))
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		t.Fatal("native generation was not revoked")
	}
	if service.Available() {
		t.Fatal("paused native service remained available")
	}
	if status, ok := graph.Status(key.Plugin); !ok || status.State != pluginlife.Failed || !status.Enabled || !errors.Is(status.Err, context.Canceled) || status.Generation == probeStatus.Generation {
		t.Fatalf("paused native status: %+v %t", status, ok)
	}
	if status, ok := graph.Status(a.id); !ok || status.State != pluginlife.Failed || !status.Enabled || status.Generation == tsStatus.Generation {
		t.Fatalf("paused TS status: %+v %t", status, ok)
	}
	if active, _ := probe.Enter(); active != nil {
		t.Fatal("paused native run stayed enterable")
	}
	card := a.status(nil, 200)
	if !card.Enabled || card.Active || card.Error == "" || card.Resources != nil {
		t.Fatalf("paused TS card: %+v", card)
	}
	if response := rpc(t, m, id, "BotStatusService/GetBalanceQueryConfig", `{}`, false); response.Code != 200 {
		t.Fatalf("management unavailable after pause: %d", response.Code)
	}
	reg, _ := rt.Engine.PluginHost()
	_, snapshot := reg.Snapshot(t.Context(), nil)
	if snapshot.Has("plugin__localdemo__echo") {
		t.Fatal("paused storage left the TS tool registered")
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	restored := m.instances[id].runtime
	a.checkDialogue("allowed", "fixture-echo", nil)
	if status, ok := restored.assembly.lifecycle.Status(a.id); !ok || status.State != pluginlife.Active || status.Generation == tsStatus.Generation {
		t.Fatalf("restart did not publish a fresh generation: %+v %t", status, ok)
	}
}

func waitForGoroutineStack(t *testing.T, needle string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 4<<20)
	for {
		n := runtime.Stack(buf, true)
		if bytes.Contains(buf[:n], []byte(needle)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for goroutine stack %q", needle)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestPluginReloadWaitsForOldSQLCommitWithoutHoldingGraph(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sql-publication").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	before := a.action("enable")
	old := p.live[a.id]
	entered, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	gate := &blockingSaveSQL{SQLConnection: m.db.SQL, entered: entered, release: release}
	original := p.db
	p.db = &storage.DB{Backend: original.Backend, SQL: gate}
	defer func() { p.db = original }()
	reg, _ := rt.Engine.PluginHost()
	run := llm.RunContext{InstanceID: id, ActorUserID: "synthetic-actor", SessionID: "allowed"}
	const name = "plugin__localdemo__echo"
	ctx, snapshot := reg.Snapshot(llm.WithRunContext(t.Context(), run), func(_ context.Context, tool string) bool { return tool == name })
	call := core.ToolCall{ID: "count", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"fixture-echo"}`}}
	invocation, ok := snapshot.Bind(call)
	if !ok {
		t.Fatal("missing count tool")
	}
	countDone := make(chan struct{})
	countErr := make(chan error, 1)
	go func() {
		result, err := invocation.Execute(ctx)
		if err == nil && result.Content != "fixture-echo #1" {
			err = errors.New("unexpected echo result: " + result.Content)
		}
		countErr <- err
		close(countDone)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("old count commit did not block")
	}
	reloadDone := make(chan error, 1)
	go func() { reloadDone <- rt.reloadPlugin(t.Context(), a.id) }()
	waitForGeneration(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.preparing[a.id] != nil
	})
	// Wait until the successor has reached the old commit gate while the
	// graph lock is released, so the publication is actually blocked there.
	waitForGoroutineStack(t, "pluginpoc.(*Candidate).PreparePublish")
	// The graph must remain responsive while the successor waits for the old
	// SQL count gate.
	responsive := make(chan error, 1)
	go func() {
		if _, ok := rt.assembly.lifecycle.Status(a.id); !ok {
			responsive <- errors.New("missing status")
			return
		}
		enter, ok := old.run.Enter()
		if !ok {
			responsive <- errors.New("old run not enterable")
			return
		}
		enter()
		responsive <- nil
	}()
	select {
	case err := <-responsive:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("graph lock held while publication waited for old SQL commit")
	}
	select {
	case <-countDone:
		t.Fatalf("old count finished while its SQL commit was blocked: %v", <-countErr)
	default:
	}
	select {
	case err := <-reloadDone:
		t.Fatalf("reload finished while old SQL commit was blocked: %v", err)
	default:
	}
	releaseOnce()
	select {
	case <-countDone:
		if err := <-countErr; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, pluginpoc.ErrDenied) && err.Error() != "tool unavailable for this request" {
			t.Fatalf("old count call failed after commit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old count call did not finish")
	}
	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not finish after SQL release")
	}
	if p.live[a.id] == old || old.valid() || snapshot.Available(t.Context(), name) {
		t.Fatal("old generation or handle remained current after publication")
	}
	after := a.do(nil, 200)
	if after.Count != 1 || len(after.Audit) != len(before.Audit)+1 {
		t.Fatalf("old count was lost or replayed: %+v", after)
	}
}

type blockingSaveSQL struct {
	storage.SQLConnection
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSaveSQL) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.SQLConnection.BeginTx(ctx, opts)
}

func TestPluginStickerCollectionGateKeepsGraphResponsive(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sticker-publication").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	a := enableStickerPlugin(t, m, id)
	oldHost := activeStickerHost(t, rt)
	var probe *pluginlife.Run
	cleaned := make(chan struct{})
	if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "probe", Version: "1", Source: pluginlife.Native,
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			probe = r
			return r.Own(func() error { close(cleaned); return nil })
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	collectDone := make(chan error, 1)
	go func() {
		collectDone <- oldHost.commit(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("old collection commit did not hold its gate")
	}
	reloadDone := make(chan error, 1)
	go func() { reloadDone <- rt.reloadPlugin(t.Context(), plugins.Sticker) }()
	waitForGeneration(t, func() bool {
		rt.plugins.mu.Lock()
		defer rt.plugins.mu.Unlock()
		return rt.plugins.preparing[plugins.Sticker] != nil
	})
	responsive := make(chan error, 1)
	go func() {
		if status, ok := rt.assembly.lifecycle.Status("probe"); !ok || status.State != pluginlife.Active {
			responsive <- errors.New("probe status unavailable")
			return
		}
		enter, ok := probe.Enter()
		if !ok {
			responsive <- errors.New("probe not enterable")
			return
		}
		enter()
		probe.Fail(errors.New("probe fault"))
		responsive <- nil
	}()
	select {
	case err := <-responsive:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("graph lock held while publication waited for sticker commit gate")
	}
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		t.Fatal("probe fault cleanup was blocked")
	}
	releaseOnce()
	select {
	case err := <-collectDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("collection commit did not finish")
	}
	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sticker publication did not finish")
	}
	if oldHost.valid() {
		t.Fatal("old sticker generation remained valid")
	}
	if current := activeStickerHost(t, rt); current == oldHost {
		t.Fatal("sticker host was not replaced atomically")
	}
	if card := a.do(nil, 200); !card.Active || card.Revision != a.do(nil, 200).Revision {
		t.Fatalf("sticker card after reload: %+v", card)
	}
}
