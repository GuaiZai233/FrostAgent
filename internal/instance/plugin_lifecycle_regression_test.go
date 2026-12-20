//go:build plugins

package instance

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/gorilla/websocket"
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
		prepareEntered := make(chan struct{})
		var prepareOnce sync.Once
		p.preparePublishHook = func() { prepareOnce.Do(func() { close(prepareEntered) }) }
		defer func() { p.preparePublishHook = nil }()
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
		select {
		case <-prepareEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("reload did not reach candidate publication preparation")
		}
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
	prepareEntered := make(chan struct{})
	var prepareOnce sync.Once
	p.preparePublishHook = func() { prepareOnce.Do(func() { close(prepareEntered) }) }
	defer func() { p.preparePublishHook = nil }()
	reloadDone := make(chan error, 1)
	go func() { reloadDone <- rt.reloadPlugin(t.Context(), a.id) }()
	waitForGeneration(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.preparing[a.id] != nil
	})
	// The hook fires after the graph lock is released and immediately before
	// the candidate waits on the old commit gate.
	select {
	case <-prepareEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("reload did not reach candidate publication preparation")
	}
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
	prepareEntered := make(chan struct{})
	var prepareOnce sync.Once
	rt.plugins.preparePublishHook = func() { prepareOnce.Do(func() { close(prepareEntered) }) }
	defer func() { rt.plugins.preparePublishHook = nil }()
	reloadDone := make(chan error, 1)
	go func() { reloadDone <- rt.reloadPlugin(t.Context(), plugins.Sticker) }()
	waitForGeneration(t, func() bool {
		rt.plugins.mu.Lock()
		defer rt.plugins.mu.Unlock()
		return rt.plugins.preparing[plugins.Sticker] != nil
	})
	// The hook fires after the graph lock is released and immediately before
	// the replacement waits on the old collection commit gate.
	select {
	case <-prepareEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("reload did not reach candidate publication preparation")
	}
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

func TestPluginPreflightReleaseReentrantCleanupRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "preflight-reentry").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	provider := pluginAdmin{t, m, id, plugins.Bundled}
	provider.action("install")
	provider.grant(plugins.Echo)
	other := pluginAdmin{t, m, id, plugins.Local}
	other.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	other.grant(plugins.Echo, plugins.Count)
	other.action("enable")
	otherBefore := other.status(nil, 200)
	var otherOld *managedPlugin
	rt.plugins.mu.Lock()
	otherOld = rt.plugins.live[other.id]
	rt.plugins.mu.Unlock()
	callbackEntered, allowReenter := make(chan struct{}), make(chan struct{})
	allowOnce := sync.OnceFunc(func() { close(allowReenter) })
	defer allowOnce()
	reentryDone := make(chan error, 1)
	if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "preflight-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: provider.id, Name: "resources"}},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			if err := r.Own(func() error {
				close(callbackEntered)
				<-allowReenter
				reentryDone <- rt.reloadPlugin(t.Context(), other.id)
				return nil
			}); err != nil {
				return err
			}
			return errors.New("fixture consumer failure")
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	providerCard := provider.do(nil, 200)
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		raw, err := json.Marshal(map[string]any{"id": provider.id, "action": "enable", "revision": providerCard.Revision})
		if err != nil {
			response <- httptest.NewRecorder()
			return
		}
		response <- provider.post(managementauth.WithLocalAdmin(t.Context()), string(raw), "")
	}()
	select {
	case <-callbackEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight release cleanup did not run")
	}
	// Cleanup reentrancy must not leave either management lock held.
	concurrent := provider.status(nil, 200)
	if !concurrent.Active || !concurrent.Enabled || concurrent.Revision == providerCard.Revision {
		t.Fatalf("concurrent status during cleanup saw inconsistent provider: %+v", concurrent)
	}
	allowOnce()
	select {
	case err := <-reentryDone:
		if err != nil {
			t.Fatalf("reentrant reload failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reentrant cleanup deadlocked")
	}
	select {
	case w := <-response:
		if w.Code != 200 {
			t.Fatalf("provider enable returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider enable deadlocked")
	}
	after := provider.do(nil, 200)
	if !after.Active || !after.Enabled || after.Error != "" || after.Revision == providerCard.Revision {
		t.Fatalf("provider approval after preflight: %+v", after)
	}
	entries, err := plugins.Read(t.Context(), m.db, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Status().ID != provider.id {
			continue
		}
		if s := entry.Status(); !s.Enabled || s.Revision != after.Revision {
			t.Fatalf("durable provider approval diverged: %+v %+v", s, after)
		}
	}
	otherAfter := other.status(nil, 200)
	if !otherAfter.Active || otherAfter.Revision != otherBefore.Revision {
		t.Fatalf("reentrant reload changed durable target status: %+v", otherAfter)
	}
	rt.plugins.mu.Lock()
	otherNew := rt.plugins.live[other.id]
	rt.plugins.mu.Unlock()
	if otherNew == nil || otherNew == otherOld || !otherNew.run.Active() {
		t.Fatal("reentrant cleanup did not replace target generation")
	}
	if status, ok := rt.assembly.lifecycle.Status("preflight-consumer"); !ok || status.State != pluginlife.Failed {
		t.Fatalf("failing consumer state: %+v %t", status, ok)
	}
}

func TestRuntimeStopCleanupCanQueryEngineWithoutLockRegression(t *testing.T) {
	for _, mode := range []string{"disable", "close"} {
		t.Run(mode, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "stop-engine").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[id].runtime
			done := make(chan struct{})
			var engineErr error
			if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
				ID: "engine-probe", Version: "1", Source: pluginlife.Native,
				Activate: func(_ context.Context, r *pluginlife.Run) error {
					return r.Own(func() error {
						_, engineErr = m.Engine(id)
						close(done)
						return nil
					})
				},
			}, true); err != nil {
				t.Fatal(err)
			}
			stopped := make(chan struct{})
			if mode == "disable" {
				go func() {
					_ = m.Enable(id, false)
					close(stopped)
				}()
			} else {
				go func() {
					m.Close()
					close(stopped)
				}()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("runtime stop cleanup blocked on instance lock")
			}
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("runtime stop did not finish")
			}
			if engineErr != nil {
				t.Fatalf("cleanup could not query engine: %v", engineErr)
			}
		})
	}
}

func TestCounterRetireCleanupReleasesManagementLocksRegression(t *testing.T) {
	for _, action := range []string{"disable", "uninstall"} {
		t.Run(action, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "counter-retire").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[id].runtime
			a := pluginAdmin{t, m, id, plugins.Local}
			a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
			a.grant(plugins.Echo, plugins.Count)
			before := a.action("enable")
			cleanupStarted, release := make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
				ID: "counter-consumer", Version: "1", Source: pluginlife.Native,
				Requires: []pluginlife.Key{{Plugin: a.id, Name: "resources"}},
				Activate: func(_ context.Context, r *pluginlife.Run) error {
					r.Service(pluginlife.Key{Plugin: a.id, Name: "resources"})
					return r.Own(func() error {
						close(cleanupStarted)
						<-release
						return nil
					})
				},
			}, true); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]any{"id": a.id, "action": action, "revision": before.Revision})
			if err != nil {
				t.Fatal(err)
			}
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response <- a.post(managementauth.WithLocalAdmin(t.Context()), string(raw), "")
			}()
			select {
			case <-cleanupStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("retiring counter cleanup did not start")
			}
			get := httptest.NewRequest(http.MethodGet, "/api/instances/"+id+"/plugins", nil)
			get = get.WithContext(managementauth.WithLocalAdmin(get.Context()))
			w := httptest.NewRecorder()
			m.ServeHTTP(w, get)
			if w.Code != 200 {
				releaseOnce()
				<-response
				t.Fatalf("concurrent status during cleanup returned %d: %s", w.Code, w.Body.String())
			}
			if action == "disable" {
				if !strings.Contains(w.Body.String(), `"enabled":false`) {
					releaseOnce()
					<-response
					t.Fatalf("concurrent status did not observe durable disable: %s", w.Body.String())
				}
			}
			releaseOnce()
			select {
			case w := <-response:
				if w.Code != 200 {
					t.Fatalf("%s returned %d: %s", action, w.Code, w.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s deadlocked during cleanup", action)
			}
			after := a.do(nil, 200)
			if after.Revision == before.Revision {
				t.Fatalf("%s did not persist a new revision: %+v", action, after)
			}
			if action == "disable" {
				if after.Enabled || after.Active {
					t.Fatalf("disabled plugin remained active: %+v", after)
				}
				reenabled := a.action("enable")
				if !reenabled.Active || !reenabled.Enabled || reenabled.Error != "" {
					t.Fatalf("re-enable after cleanup failed: %+v", reenabled)
				}
			} else if after.Installed || after.Active {
				t.Fatalf("uninstalled plugin remained visible: %+v", after)
			}
		})
	}
}

func TestStickerDisabledMetadataDoesNotResurrectAfterUninstallRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sticker-metadata").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	a := enableStickerPlugin(t, m, id)
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "sticker-dependent", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: plugins.Sticker, Name: "resources"}},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			r.Service(pluginlife.Key{Plugin: plugins.Sticker, Name: "resources"})
			return r.Own(func() error {
				close(cleanupStarted)
				<-release
				return nil
			})
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	before := a.do(nil, 200)
	disableBody, err := json.Marshal(map[string]any{"id": plugins.Sticker, "action": "disable", "revision": before.Revision})
	if err != nil {
		t.Fatal(err)
	}
	disableResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		disableResponse <- a.post(managementauth.WithLocalAdmin(t.Context()), string(disableBody), "")
	}()
	select {
	case <-cleanupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("dependent cleanup did not start")
	}
	disabled := a.do(nil, 200)
	if disabled.Enabled || disabled.Active || disabled.Revision == before.Revision {
		t.Fatalf("disable was not durable before cleanup: %+v", disabled)
	}
	uninstallBody, err := json.Marshal(map[string]any{"id": plugins.Sticker, "action": "uninstall", "revision": disabled.Revision})
	if err != nil {
		t.Fatal(err)
	}
	uninstall := a.post(managementauth.WithLocalAdmin(t.Context()), string(uninstallBody), "")
	if uninstall.Code != 200 {
		releaseOnce()
		<-disableResponse
		t.Fatalf("concurrent uninstall returned %d: %s", uninstall.Code, uninstall.Body.String())
	}
	uninstalled := a.do(nil, 200)
	if uninstalled.Installed || uninstalled.Enabled || uninstalled.Active || uninstalled.Revision == disabled.Revision {
		releaseOnce()
		<-disableResponse
		t.Fatalf("uninstall was not durable: %+v", uninstalled)
	}
	releaseOnce()
	select {
	case w := <-disableResponse:
		if w.Code != 200 {
			t.Fatalf("disable returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disable cleanup did not finish")
	}
	if status, ok := rt.assembly.lifecycle.Status(plugins.Sticker); ok {
		releaseOnce()
		t.Fatalf("disabled metadata resurrected after uninstall: %+v", status)
	}
	if card := a.do(nil, 200); card.Installed || card.Enabled || card.Active || card.Revision != uninstalled.Revision {
		releaseOnce()
		t.Fatalf("post-cleanup status changed uninstall: %+v", card)
	}
}

type pauseHoldSaveSQL struct {
	storage.SQLConnection
	pause   func()
	blocked chan struct{}
}

func (s pauseHoldSaveSQL) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	s.pause()
	select {
	case <-s.blocked:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.SQLConnection.BeginTx(ctx, opts)
}

func TestPluginPauseInsideActivateBeforeSaveRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "pause-activate").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	before := a.grant(plugins.Echo)
	entered, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	p.mu.Lock()
	p.activationHook = func(run *pluginlife.Run) {
		close(entered)
		<-release
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activationHook = nil
		p.mu.Unlock()
	}()
	response := make(chan *httptest.ResponseRecorder, 1)
	body, err := json.Marshal(map[string]any{"id": a.id, "action": "enable", "revision": before.Revision})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		response <- a.post(managementauth.WithLocalAdmin(t.Context()), string(body), "")
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("real TS activation did not reach pre-save pause point")
	}
	if entries, err := plugins.Read(t.Context(), m.db, id); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			if s := entry.Status(); s.ID == a.id && (s.Enabled || s.Revision != before.Revision) {
				t.Fatalf("activation pause happened after durable save: %+v", s)
			}
		}
	}
	if state, ok := rt.assembly.lifecycle.Status(a.id); !ok || state.State != pluginlife.Starting || p.live[a.id] != nil {
		t.Fatalf("activation pause graph state: %+v %t live=%v", state, ok, p.live[a.id])
	}
	reg, _ := rt.Engine.PluginHost()
	_, snapshot := reg.Snapshot(t.Context(), nil)
	if snapshot.Has("plugin__bundled__echo") {
		t.Fatal("pre-save activation exposed TS tool")
	}
	rt.Engine.PauseOnStorageError(errors.New("fixture pause inside activation"))
	releaseOnce()
	select {
	case w := <-response:
		if w.Code != 500 {
			t.Fatalf("paused activation returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("paused activation deadlocked")
	}
	after := a.do(nil, 200)
	if after.Enabled || after.Active || after.Revision != before.Revision {
		t.Fatalf("paused activation changed durable approval: %+v", after)
	}
	if state, ok := rt.assembly.lifecycle.Status(a.id); ok {
		t.Fatalf("paused activation retained graph slot: %+v", state)
	}
	if p.live[a.id] != nil {
		t.Fatal("paused activation retained live generation")
	}
	_, snapshot = reg.Snapshot(t.Context(), nil)
	if snapshot.Has("plugin__bundled__echo") {
		t.Fatal("paused activation left tool registered")
	}
	occupied := occupyPluginEcho(t, rt, a.id)
	occupied.Dispose()
	p.mu.Lock()
	attempts := len(p.failedStarts)
	p.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("paused activation retained %d failed start cleanups", attempts)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	restored := a.do(nil, 200)
	if restored.Enabled || restored.Active || restored.Revision != before.Revision {
		t.Fatalf("restart resurrected failed activation: %+v", restored)
	}
	enabled := a.action("enable")
	if !enabled.Active || !enabled.Enabled || enabled.Error != "" {
		t.Fatalf("enable after restart failed: %+v", enabled)
	}
	a.checkDialogue("allowed", "fixture-echo", nil)
}

func TestPluginHeldPauseLateFailedStartCleanupRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "held-pause-late").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	before := a.grant(plugins.Echo)
	blocked, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var applied atomic.Bool
	p.mu.Lock()
	p.activationHook = func(run *pluginlife.Run) {
		if applied.CompareAndSwap(false, true) {
			if err := run.Own(func() error {
				close(blocked)
				<-release
				return nil
			}); err != nil {
				t.Errorf("register blocking cleanup: %v", err)
			}
		}
	}
	p.mu.Unlock()
	original := p.db
	p.db = &storage.DB{Backend: original.Backend, SQL: pauseHoldSaveSQL{
		SQLConnection: original.SQL,
		pause:         func() { rt.Engine.PauseOnStorageError(errors.New("fixture pause during save")) },
		blocked:       blocked,
	}}
	defer func() { p.db = original }()
	body, err := json.Marshal(map[string]any{"id": a.id, "action": "enable", "revision": before.Revision})
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- a.post(managementauth.WithLocalAdmin(t.Context()), string(body), "")
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("held generation cleanup did not block")
	}
	// parentCanceled detached the held generation before Save returned. The
	// HTTP retire sees no owned run; unlock cleanup finishes empty while the
	// native Own callback is still blocked before recordFailedStart.
	select {
	case w := <-response:
		if w.Code != 200 {
			releaseOnce()
			t.Fatalf("paused save returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		releaseOnce()
		t.Fatal("paused save did not finish while cleanup blocked")
	}
	afterSave := a.do(nil, 200)
	if !afterSave.Enabled || afterSave.Active || afterSave.Revision == before.Revision {
		releaseOnce()
		t.Fatalf("paused save did not persist enabled intent: %+v", afterSave)
	}
	stopped := make(chan struct{})
	go func() {
		_ = m.Enable(id, false)
		close(stopped)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		stoppedIntent := p.stopped
		p.mu.Unlock()
		if stoppedIntent {
			break
		}
		if time.Now().After(deadline) {
			releaseOnce()
			t.Fatal("stop did not reach plugin shutdown")
		}
		time.Sleep(2 * time.Millisecond)
	}
	releaseOnce()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop deadlocked waiting for late failed-start cleanup")
	}
	p.mu.Lock()
	left := len(p.failedStarts)
	p.mu.Unlock()
	if left != 0 {
		t.Fatalf("late failed-start cleanup was lost: %d pending", left)
	}
	p.mu.Lock()
	p.activationHook = nil
	p.mu.Unlock()
}

func TestNewInboundWhileStoppingRejectedRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "stop-inbound").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	provider := pluginAdmin{t, m, id, plugins.Bundled}
	provider.action("install")
	provider.grant(plugins.Echo)
	provider.action("enable")
	cleanupStarted, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "stop-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: provider.id, Name: "resources"}},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			r.Service(pluginlife.Key{Plugin: provider.id, Name: "resources"})
			return r.Own(func() error {
				close(cleanupStarted)
				<-release
				return nil
			})
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/instances/" + id + "/ws/onebot"
	dialer := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	stopped := make(chan error, 1)
	go func() { stopped <- m.Enable(id, false) }()
	select {
	case <-cleanupStarted:
	case <-time.After(5 * time.Second):
		releaseOnce()
		t.Fatal("stop cleanup did not block")
	}
	conn, resp, dialErr := dialer.Dial(wsURL, nil)
	if conn != nil {
		_ = conn.Close()
	}
	releaseOnce()
	if err := <-stopped; err != nil {
		t.Fatalf("stop failed: %v", err)
	}
	if dialErr == nil {
		t.Fatal("new inbound websocket handshake succeeded while runtime was stopping")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stopping runtime rejected handshake with %#v: %v", resp, dialErr)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("restarted runtime rejected normal websocket: %v", err)
	}
	_ = conn.Close()
}

func TestPluginStickerEnableConsumerCleanupOutsideLocksRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sticker-enable").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	other := pluginAdmin{t, m, id, plugins.Local}
	other.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	other.grant(plugins.Echo, plugins.Count)
	other.action("enable")
	otherBefore := other.status(nil, 200)
	var otherOld *managedPlugin
	p.mu.Lock()
	otherOld = p.live[other.id]
	p.mu.Unlock()
	sticker := pluginAdmin{t, m, id, plugins.Sticker}
	installed := sticker.do(map[string]any{"action": "install", "version": "1.0.0"}, 200)
	sticker.do(map[string]any{"action": "grant", "grants": installed.Permissions, "sessions": []string{}, "allSessions": true, "confirm": true}, 200)
	cleanup := make(chan struct{})
	var locked, reloadErr error
	var lockedMu sync.Mutex
	if err := rt.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "sticker-enable-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: plugins.Sticker, Name: "resources"}},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			r.Service(pluginlife.Key{Plugin: plugins.Sticker, Name: "resources"})
			if err := r.Own(func() error {
				if !p.mu.TryLock() {
					lockedMu.Lock()
					locked = errors.New("plugin set lock held during dependent rollback")
					lockedMu.Unlock()
				} else {
					p.mu.Unlock()
					err := rt.reloadPlugin(t.Context(), other.id)
					lockedMu.Lock()
					reloadErr = err
					lockedMu.Unlock()
				}
				close(cleanup)
				return nil
			}); err != nil {
				return err
			}
			return errors.New("fixture consumer activation failure")
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	status := sticker.do(map[string]any{"action": "enable", "confirm": true}, 200)
	if !status.Active || !status.Enabled || status.Error != "" {
		t.Fatalf("sticker enable failed: %+v", status)
	}
	select {
	case <-cleanup:
	case <-time.After(5 * time.Second):
		t.Fatal("dependent rollback cleanup did not run")
	}
	lockedMu.Lock()
	lockedErr, reentryErr := locked, reloadErr
	lockedMu.Unlock()
	if lockedErr != nil {
		t.Fatal(lockedErr)
	}
	if reentryErr != nil {
		t.Fatalf("dependent cleanup could not reenter management: %v", reentryErr)
	}
	otherAfter := other.status(nil, 200)
	if !otherAfter.Active || otherAfter.Revision != otherBefore.Revision {
		t.Fatalf("reentrant reload changed other status: %+v", otherAfter)
	}
	p.mu.Lock()
	otherNew := p.live[other.id]
	p.mu.Unlock()
	if otherNew == nil || otherNew == otherOld || !otherNew.run.Active() {
		t.Fatal("dependent cleanup did not reload target generation")
	}
	if state, ok := rt.assembly.lifecycle.Status("sticker-enable-consumer"); !ok || state.State != pluginlife.Failed {
		t.Fatalf("failing consumer state: %+v %t", state, ok)
	}
}

func TestPluginLateFailedStartCleanupWithoutStopRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "held-pause-late-nostop").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	rt := item.runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	before := a.grant(plugins.Echo)
	blocked, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	cleanupRan := make(chan error, 1)
	var cleanups atomic.Int32
	var applied atomic.Bool
	p.mu.Lock()
	p.activationHook = func(run *pluginlife.Run) {
		if applied.CompareAndSwap(false, true) {
			if err := run.Own(func() error {
				close(blocked)
				<-release
				return nil
			}); err != nil {
				t.Errorf("register blocking cleanup: %v", err)
			}
		}
	}
	p.failedStartHook = func(dispose func() error) func() error {
		return func() error {
			cleanups.Add(1)
			var lockErr error
			if !p.mu.TryLock() {
				lockErr = errors.New("plugin set lock held during late failed-start cleanup")
			} else {
				p.mu.Unlock()
			}
			if !item.op.TryRLock() {
				lockErr = errors.Join(lockErr, errors.New("instance operation lock held during late failed-start cleanup"))
			} else {
				item.op.RUnlock()
			}
			cleanupRan <- lockErr
			return dispose()
		}
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activationHook = nil
		p.failedStartHook = nil
		p.mu.Unlock()
	}()
	original := p.db
	p.db = &storage.DB{Backend: original.Backend, SQL: pauseHoldSaveSQL{
		SQLConnection: original.SQL,
		pause:         func() { rt.Engine.PauseOnStorageError(errors.New("fixture pause during save")) },
		blocked:       blocked,
	}}
	defer func() { p.db = original }()
	body, err := json.Marshal(map[string]any{"id": a.id, "action": "enable", "revision": before.Revision})
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- a.post(managementauth.WithLocalAdmin(t.Context()), string(body), "")
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("held generation cleanup did not block")
	}
	select {
	case w := <-response:
		if w.Code != 200 {
			releaseOnce()
			t.Fatalf("paused save returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		releaseOnce()
		t.Fatal("paused save did not finish while cleanup blocked")
	}
	afterSave := a.do(nil, 200)
	if !afterSave.Enabled || afterSave.Active || afterSave.Revision == before.Revision {
		releaseOnce()
		t.Fatalf("paused save did not persist enabled intent: %+v", afterSave)
	}
	releaseOnce()
	select {
	case lockErr := <-cleanupRan:
		if lockErr != nil {
			t.Fatal(lockErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("late failed-start cleanup stayed queued without later request or stop")
	}
	if cleanups.Load() != 1 {
		t.Fatalf("late failed-start cleanup ran %d times", cleanups.Load())
	}
	p.mu.Lock()
	left := len(p.failedStarts)
	p.mu.Unlock()
	if left != 0 {
		t.Fatalf("late failed-start cleanup stayed queued: %d pending", left)
	}
	m.Close()
	if cleanups.Load() != 1 {
		t.Fatalf("late failed-start cleanup replayed on close: %d", cleanups.Load())
	}
}

func TestStartupActivationRollbackOutsideLocksRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "startup-activation-rollback").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	bundled := pluginAdmin{t, m, id, plugins.Bundled}
	installEchoPlugin(t, bundled, "")
	local := pluginAdmin{t, m, id, plugins.Local}
	local.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	local.grant(plugins.Echo, plugins.Count)
	local.action("enable")
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	fresh, _, err := m.buildFresh(id, item, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fresh.Stop)
	p := &fresh.plugins
	cleanupDone := make(chan error, 1)
	if err := fresh.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "startup-failing-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: plugins.Bundled, Name: "resources"}},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			run.Service(pluginlife.Key{Plugin: plugins.Bundled, Name: "resources"})
			if err := run.Own(func() error {
				if !p.mu.TryLock() {
					cleanupDone <- errors.New("plugin set lock held during startup dependency rollback")
					return nil
				}
				p.mu.Unlock()
				p.mu.Lock()
				oldLocal := p.live[plugins.Local]
				p.mu.Unlock()
				err := fresh.reloadPlugin(t.Context(), plugins.Local)
				p.mu.Lock()
				newLocal := p.live[plugins.Local]
				p.mu.Unlock()
				if err != nil {
					cleanupDone <- err
					return nil
				}
				if oldLocal == nil || newLocal == nil || newLocal == oldLocal || !newLocal.run.Active() {
					cleanupDone <- errors.New("startup rollback reload did not replace local generation")
					return nil
				}
				cleanupDone <- nil
				return nil
			}); err != nil {
				cleanupDone <- err
				return err
			}
			return errors.New("fixture startup consumer failure")
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	healthyActivated := make(chan struct{}, 1)
	if err := fresh.assembly.lifecycle.Register(t.Context(), pluginlife.Definition{
		ID: "startup-healthy-consumer", Version: "1", Source: pluginlife.Native,
		Requires: []pluginlife.Key{{Plugin: plugins.Bundled, Name: "resources"}},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			run.Service(pluginlife.Key{Plugin: plugins.Bundled, Name: "resources"})
			select {
			case healthyActivated <- struct{}{}:
			default:
			}
			return nil
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	go func() {
		fresh.StartBackground()
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("startup activation blocked on host locks")
	}
	select {
	case err := <-cleanupDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup dependency rollback did not finish")
	}
	select {
	case <-healthyActivated:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting consumer did not become visible after bulk startup")
	}
	for _, id := range []string{plugins.Bundled, plugins.Local} {
		status, ok := fresh.assembly.lifecycle.Status(id)
		if !ok || !status.Enabled || status.State != pluginlife.Active {
			t.Fatalf("bulk startup did not publish %s: %+v %t", id, status, ok)
		}
		p.mu.Lock()
		live := p.live[id]
		p.mu.Unlock()
		if live == nil || !live.run.Active() {
			t.Fatalf("bulk startup mapping missing for %s", id)
		}
	}
	if status, ok := fresh.assembly.lifecycle.Status("startup-failing-consumer"); !ok || !status.Enabled || status.State != pluginlife.Failed {
		t.Fatalf("failing consumer status: %+v %t", status, ok)
	}
	if status, ok := fresh.assembly.lifecycle.Status("startup-healthy-consumer"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("waiting consumer status: %+v %t", status, ok)
	}
}

func TestStartupPauseLateFailedStartCleanupRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "startup-pause-failed-start").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	bundled := pluginAdmin{t, m, id, plugins.Bundled}
	installEchoPlugin(t, bundled, "")
	local := pluginAdmin{t, m, id, plugins.Local}
	local.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	local.grant(plugins.Echo, plugins.Count)
	local.action("enable")
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	fresh, _, err := m.buildFresh(id, item, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fresh.Stop)
	p := &fresh.plugins
	blocked, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var blockedOnce, pausedOnce atomic.Bool
	var cleanups atomic.Int32
	cleanupResults := make(chan error, 4)
	var probe sync.Mutex
	p.mu.Lock()
	p.activationHook = func(run *pluginlife.Run) {
		switch run.ID() {
		case plugins.Bundled:
			if blockedOnce.CompareAndSwap(false, true) {
				if err := run.Own(func() error {
					close(blocked)
					<-release
					return nil
				}); err != nil {
					t.Errorf("register blocking startup cleanup: %v", err)
				}
			}
		case plugins.Local:
			if pausedOnce.CompareAndSwap(false, true) {
				fresh.Engine.PauseOnStorageError(errors.New("fixture pause during startup local activation"))
				select {
				case <-blocked:
				case <-time.After(5 * time.Second):
					t.Errorf("bundled startup cleanup did not block during local activation pause")
				}
			}
		}
	}
	p.failedStartHook = func(dispose func() error) func() error {
		return func() error {
			cleanups.Add(1)
			probe.Lock()
			var lockErr error
			if !p.mu.TryLock() {
				lockErr = errors.New("plugin set lock held during startup failed-start cleanup")
			} else {
				p.mu.Unlock()
			}
			probe.Unlock()
			err := dispose()
			if lockErr != nil {
				err = errors.Join(lockErr, err)
			}
			cleanupResults <- err
			return err
		}
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activationHook = nil
		p.failedStartHook = nil
		p.mu.Unlock()
	}()
	started := make(chan struct{})
	go func() {
		fresh.StartBackground()
		close(started)
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		releaseOnce()
		t.Fatal("bundled startup cleanup did not reach the pause barrier")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		releaseOnce()
		t.Fatal("StartBackground did not return while startup cleanup was blocked")
	}
	releaseOnce()
	closed := make(chan struct{})
	go func() {
		_ = fresh.assembly.lifecycle.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("lifecycle Close did not complete after startup pause cleanup")
	}
	p.mu.Lock()
	left := len(p.failedStarts)
	p.mu.Unlock()
	if left != 0 {
		t.Fatalf("late startup failed-start cleanup stayed queued: %d pending", left)
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-cleanupResults:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("startup cleanup %d did not run outside host locks", i+1)
		}
	}
	if got := cleanups.Load(); got != 2 {
		t.Fatalf("startup failed-start cleanup ran %d times", got)
	}
	p.mu.Lock()
	left = len(p.failedStarts)
	p.mu.Unlock()
	if left != 0 {
		t.Fatalf("startup failed-start queue was not drained: %d pending", left)
	}
}

type watchedResponseWriter struct {
	mu        sync.Mutex
	header    http.Header
	status    int
	body      bytes.Buffer
	wrote     chan struct{}
	wroteOnce sync.Once
	onWrite   func()
}

func newWatchedResponseWriter(onWrite func()) *watchedResponseWriter {
	return &watchedResponseWriter{header: make(http.Header), wrote: make(chan struct{}), onWrite: onWrite}
}

func (w *watchedResponseWriter) Header() http.Header { return w.header }

func (w *watchedResponseWriter) markWrite() {
	w.wroteOnce.Do(func() {
		if w.onWrite != nil {
			w.onWrite()
		}
		close(w.wrote)
	})
}

func (w *watchedResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
	w.markWrite()
}

func (w *watchedResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.mu.Unlock()
	w.markWrite()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *watchedResponseWriter) StatusCode() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *watchedResponseWriter) Body() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.body.Bytes())
}

func (w *watchedResponseWriter) Wrote() bool {
	select {
	case <-w.wrote:
		return true
	default:
		return false
	}
}

func pluginManagementRequest(ctx context.Context, id, body string) *http.Request {
	r := httptest.NewRequestWithContext(managementauth.WithLocalAdmin(ctx), http.MethodPost, "/api/instances/"+id+"/plugins", strings.NewReader(body))
	return r
}

func readPluginStatusHTTP(t *testing.T, m *Manager, id, target string) pluginStatus {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/instances/"+id+"/plugins", nil)
	req = req.WithContext(managementauth.WithLocalAdmin(req.Context()))
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("plugin status GET returned %d: %s", w.Code, w.Body.String())
	}
	return pluginStatusFromBody(t, w.Body.Bytes(), target)
}

func pluginStatusFromBody(t *testing.T, body []byte, target string) pluginStatus {
	t.Helper()
	var result struct {
		Plugins []pluginStatus `json:"plugins"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode plugin statuses: %v: %.300s", err, body)
	}
	for _, item := range result.Plugins {
		if item.ID == target {
			return item
		}
	}
	t.Fatalf("plugin %s missing from response: %.300s", target, body)
	return pluginStatus{}
}

func waitPluginDisabledSQL(t *testing.T, m *Manager, id, target string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if stored := storedPluginStatus(t, m, id, target); !stored.Enabled {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("SQL did not persist disabled plugin %s", target)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitPluginDisabledHTTP(t *testing.T, m *Manager, id, target string) pluginStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req := httptest.NewRequest(http.MethodGet, "/api/instances/"+id+"/plugins", nil)
		req = req.WithContext(managementauth.WithLocalAdmin(req.Context()))
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		if w.Code == http.StatusConflict {
			if time.Now().After(deadline) {
				t.Fatalf("plugin status GET stayed busy: %s", w.Body.String())
			}
			time.Sleep(time.Millisecond)
			continue
		}
		if w.Code != http.StatusOK {
			t.Fatalf("plugin status GET returned %d: %s", w.Code, w.Body.String())
		}
		status := pluginStatusFromBody(t, w.Body.Bytes(), target)
		if !status.Enabled && !status.Active {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin %s was not durably disabled: %+v", target, status)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitInstanceSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func storedPluginStatus(t *testing.T, m *Manager, id, target string) plugins.Status {
	t.Helper()
	entries, err := plugins.Read(t.Context(), m.db, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if status := entry.Status(); status.ID == target {
			return status
		}
	}
	t.Fatalf("plugin %s missing from SQL", target)
	return plugins.Status{}
}

func TestPluginDisableWaitsForReloadActivationRollbackHTTP(t *testing.T) {
	for _, plugin := range []string{plugins.Bundled, plugins.Sticker} {
		for _, abortBeforeDisable := range []bool{false, true} {
			mode := "activating"
			if abortBeforeDisable {
				mode = "aborting"
			}
			t.Run(plugin+"/"+mode, func(t *testing.T) {
				m := testManager(t)
				id := create(t, m, "reload-disable-http").ID
				if err := m.Enable(id, true); err != nil {
					t.Fatal(err)
				}
				rt := m.instances[id].runtime
				item := m.instances[id]
				p := &rt.plugins
				graph := rt.assembly.lifecycle
				var a pluginAdmin
				if plugin == plugins.Sticker {
					a = enableStickerPlugin(t, m, id)
				} else {
					a = pluginAdmin{t, m, id, plugins.Bundled}
					a.action("install")
					a.grant(plugins.Echo)
					a.action("enable")
				}
				before := a.do(nil, 200)
				p.mu.Lock()
				old := p.live[plugin]
				p.mu.Unlock()
				if old == nil || !old.run.Active() {
					t.Fatal("fixture plugin generation is not live")
				}
				oldStatus, ok := graph.Status(plugin)
				if !ok || oldStatus.State != pluginlife.Active {
					t.Fatalf("fixture graph status: %+v %t", oldStatus, ok)
				}
				oldGen := oldStatus.Generation

				activateEntered := make(chan struct{})
				activateCanceled := make(chan struct{})
				releaseActivate := make(chan struct{})
				releaseActivateOnce := sync.OnceFunc(func() { close(releaseActivate) })
				defer releaseActivateOnce()
				ownStarted := make(chan struct{})
				releaseOwn := make(chan struct{})
				var cleanupReleased atomic.Bool
				releaseOwnOnce := sync.OnceFunc(func() {
					cleanupReleased.Store(true)
					close(releaseOwn)
				})
				defer releaseOwnOnce()

				var hookCalls atomic.Int32
				p.mu.Lock()
				p.activationHook = func(run *pluginlife.Run) {
					if hookCalls.Add(1) != 1 {
						return
					}
					if err := run.Own(func() error {
						close(ownStarted)
						<-releaseOwn
						return nil
					}); err != nil {
						t.Errorf("register blocking rollback cleanup: %v", err)
					}
					close(activateEntered)
					if abortBeforeDisable {
						<-releaseActivate
						return
					}
					<-run.Context().Done()
					close(activateCanceled)
					<-releaseActivate
				}
				p.mu.Unlock()
				defer func() {
					p.mu.Lock()
					p.activationHook = nil
					p.mu.Unlock()
				}()

				reloadCtx := t.Context()
				var cancelReload context.CancelFunc
				if abortBeforeDisable {
					reloadCtx, cancelReload = context.WithCancel(t.Context())
					defer cancelReload()
				}
				reloadW := newWatchedResponseWriter(nil)
				reloadDone := make(chan struct{})
				go func() {
					m.ServeHTTP(reloadW, pluginManagementRequest(reloadCtx, id, reloadCommand(before)))
					close(reloadDone)
				}()
				waitInstanceSignal(t, activateEntered, "reload activation pause")

				var earlyWrite atomic.Bool
				disableW := newWatchedResponseWriter(func() {
					if !cleanupReleased.Load() {
						earlyWrite.Store(true)
					}
				})
				disableBody, err := json.Marshal(map[string]any{"id": plugin, "action": "disable", "revision": before.Revision})
				if err != nil {
					t.Fatal(err)
				}
				disableDone := make(chan struct{})
				startDisable := func() {
					go func() {
						m.ServeHTTP(disableW, pluginManagementRequest(t.Context(), id, string(disableBody)))
						close(disableDone)
					}()
				}
				if abortBeforeDisable {
					// Cancel the reload request, let Activate return, and pause in
					// the candidate's Own rollback before invoking host disable.
					cancelReload()
					releaseActivateOnce()
					waitInstanceSignal(t, ownStarted, "reload candidate abort rollback")
					startDisable()
				} else {
					startDisable()
					waitInstanceSignal(t, activateCanceled, "reload candidate cancellation")
				}

				waitPluginDisabledSQL(t, m, id, plugin)
				disabled := waitPluginDisabledHTTP(t, m, id, plugin)
				if disabled.Enabled || disabled.Active || disabled.Revision == before.Revision {
					t.Fatalf("disable was not durable before rollback finished: %+v", disabled)
				}
				if disableW.Wrote() || earlyWrite.Load() {
					t.Fatal("disable HTTP response was written before candidate rollback completed")
				}
				select {
				case <-disableDone:
					t.Fatal("disable completed while candidate activation was still blocked")
				default:
				}
				if !item.op.TryRLock() {
					t.Fatal("instance operation lock held while disable waited for rollback")
				} else {
					item.op.RUnlock()
				}
				if !p.mu.TryLock() {
					t.Fatal("plugin set lock held while disable waited for rollback")
				} else {
					p.mu.Unlock()
				}
				if status, ok := graph.Status(plugin); ok {
					t.Fatalf("disabled plugin slot remained in graph: %+v", status)
				}
				if old.run.Active() || old.valid() {
					t.Fatal("old generation remained active during reload disable")
				}

				if !abortBeforeDisable {
					releaseActivateOnce()
					waitInstanceSignal(t, ownStarted, "candidate rollback Own cleanup")
				}
				if disableW.Wrote() || earlyWrite.Load() {
					t.Fatal("disable HTTP response was written before Own rollback finished")
				}
				select {
				case <-disableDone:
					t.Fatal("disable completed while candidate Own rollback was blocked")
				default:
				}
				if status := readPluginStatusHTTP(t, m, id, plugin); status.Enabled || status.Active {
					t.Fatalf("status changed while rollback was blocked: %+v", status)
				}
				retiring := readPluginStatusHTTP(t, m, id, plugin)
				storedBefore := storedPluginStatus(t, m, id, plugin)
				if retiring.Enabled || retiring.Active || storedBefore.Enabled {
					t.Fatalf("plugin was not disabled before conflicting writes: %+v %+v", retiring, storedBefore)
				}
				p.mu.Lock()
				failureBefore := p.failures[plugin]
				p.mu.Unlock()
				for _, action := range []string{"enable", "disable"} {
					body := map[string]any{"id": plugin, "action": action, "revision": retiring.Revision}
					if action == "enable" && plugin == plugins.Sticker {
						body["confirm"] = true
					}
					encoded, err := json.Marshal(body)
					if err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					m.ServeHTTP(w, pluginManagementRequest(t.Context(), id, string(encoded)))
					if w.Code != http.StatusConflict {
						t.Errorf("%s during retiring cleanup returned %d, want 409: %s", action, w.Code, w.Body.String())
					}
					if disableW.Wrote() || earlyWrite.Load() {
						t.Errorf("%s raced an early first-disable response", action)
					}
					select {
					case <-disableDone:
						t.Errorf("%s completed while first disable cleanup was blocked", action)
					default:
					}
					status := readPluginStatusHTTP(t, m, id, plugin)
					if status.Enabled || status.Active || status.Revision != retiring.Revision || status.Error != retiring.Error {
						t.Errorf("%s changed visible status while retiring: before=%+v after=%+v", action, retiring, status)
					}
					stored := storedPluginStatus(t, m, id, plugin)
					if stored.Enabled || stored.Active || stored.Revision != storedBefore.Revision || stored.Error != storedBefore.Error {
						t.Errorf("%s changed SQL status while retiring: before=%+v after=%+v", action, storedBefore, stored)
					}
					p.mu.Lock()
					failureAfter := p.failures[plugin]
					p.mu.Unlock()
					if failureAfter != failureBefore {
						t.Errorf("%s changed failure record: before=%q after=%q", action, failureBefore, failureAfter)
					}
				}

				releaseOwnOnce()
				waitInstanceSignal(t, disableDone, "disable completion after rollback")
				if earlyWrite.Load() {
					t.Fatal("disable wrote its HTTP response before rollback completed")
				}
				if disableW.StatusCode() != http.StatusOK {
					t.Fatalf("disable returned %d: %s", disableW.StatusCode(), disableW.Body())
				}
				disabled = pluginStatusFromBody(t, disableW.Body(), plugin)
				if disabled.Enabled || disabled.Active || disabled.Error != "" {
					t.Fatalf("disable response status: %+v", disabled)
				}
				if stored := storedPluginStatus(t, m, id, plugin); stored.Enabled || stored.Active {
					t.Fatalf("SQL retained enabled plugin after disable: %+v", stored)
				}

				enableCommand := map[string]any{"id": plugin, "action": "enable", "revision": disabled.Revision}
				if plugin == plugins.Sticker {
					enableCommand["confirm"] = true
				}
				enabled := a.do(enableCommand, 200)
				if !enabled.Enabled || !enabled.Active || enabled.Error != "" {
					t.Fatalf("immediate re-enable after rollback failed: %+v", enabled)
				}
				if stored := storedPluginStatus(t, m, id, plugin); !stored.Enabled {
					t.Fatalf("SQL did not persist re-enable: %+v", stored)
				}
				status, ok := graph.Status(plugin)
				if !ok || !status.Enabled || status.State != pluginlife.Active || status.Generation == oldGen {
					t.Fatalf("graph did not publish fresh generation: %+v %t old=%d", status, ok, oldGen)
				}
				p.mu.Lock()
				fresh := p.live[plugin]
				p.mu.Unlock()
				if fresh == nil || fresh == old || !fresh.run.Active() || fresh.run.Generation != status.Generation {
					t.Fatalf("fresh live mapping invalid: fresh=%v old=%v", fresh, old)
				}
				if old.run.Active() || old.valid() {
					t.Fatal("old generation remained valid after re-enable")
				}
				waitInstanceSignal(t, reloadDone, "old reload response")
				if reloadW.StatusCode() != http.StatusConflict {
					t.Fatalf("old reload returned %d, want 409: %s", reloadW.StatusCode(), reloadW.Body())
				}
				if plugin == plugins.Sticker {
					if oldHost, ok := old.pluginRuntime.(*stickerHost); ok {
						if oldHost.valid() || activeStickerHost(t, rt) == oldHost {
							t.Fatal("old sticker generation retained authority")
						}
					}
					stickerDialogue(t, rt, stickerRun(id), "", "", true)
				} else {
					a.checkDialogue("allowed", "fixture-echo", nil)
				}
			})
		}
	}
}

func TestPluginReloadReservationReleasedAcrossDisableAndReenableRegression(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "reload-reservation").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	p := &rt.plugins
	graph := rt.assembly.lifecycle
	a := pluginAdmin{t, m, id, plugins.Bundled}
	installEchoPlugin(t, a, "")
	before := a.do(nil, 200)

	firstEntered := make(chan struct{})
	firstCanceled := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseFirstOnce := sync.OnceFunc(func() { close(releaseFirst) })
	defer releaseFirstOnce()
	hookEntered := make(chan struct{})
	releaseHook := make(chan struct{})
	releaseHookOnce := sync.OnceFunc(func() { close(releaseHook) })
	defer releaseHookOnce()
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	releaseSecondOnce := sync.OnceFunc(func() { close(releaseSecond) })
	defer releaseSecondOnce()

	var hookOnce sync.Once
	p.mu.Lock()
	p.activationHook = func(run *pluginlife.Run) {
		close(firstEntered)
		<-run.Context().Done()
		close(firstCanceled)
		<-releaseFirst
	}
	p.reloadCleanupHook = func() {
		hookOnce.Do(func() {
			close(hookEntered)
			<-releaseHook
		})
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activationHook = nil
		p.reloadCleanupHook = nil
		p.mu.Unlock()
	}()

	reloadA := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reloadA <- a.post(managementauth.WithLocalAdmin(t.Context()), reloadCommand(before), "")
	}()
	waitInstanceSignal(t, firstEntered, "old reload activation")

	disableBody, err := json.Marshal(map[string]any{"id": plugins.Bundled, "action": "disable", "revision": before.Revision})
	if err != nil {
		t.Fatal(err)
	}
	disableResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		disableResponse <- a.post(managementauth.WithLocalAdmin(t.Context()), string(disableBody), "")
	}()
	waitInstanceSignal(t, firstCanceled, "old reload cancellation")
	releaseFirstOnce()
	waitInstanceSignal(t, hookEntered, "old reload deferred reservation release")

	var disabledResp *httptest.ResponseRecorder
	select {
	case disabledResp = <-disableResponse:
	case <-time.After(5 * time.Second):
		t.Fatal("disable did not finish after old reload rollback")
	}
	if disabledResp.Code != http.StatusOK {
		t.Fatalf("disable returned %d: %s", disabledResp.Code, disabledResp.Body.String())
	}
	disabled := pluginStatusFromBody(t, disabledResp.Body.Bytes(), plugins.Bundled)

	p.mu.Lock()
	p.activationHook = nil
	p.mu.Unlock()
	enabled := a.do(map[string]any{"id": plugins.Bundled, "action": "enable", "revision": disabled.Revision}, 200)
	if !enabled.Enabled || !enabled.Active || enabled.Error != "" {
		t.Fatalf("immediate re-enable failed: %+v", enabled)
	}
	enabledAfter := a.do(nil, 200)
	if !enabledAfter.Enabled || !enabledAfter.Active {
		t.Fatalf("enabled status after re-enable: %+v", enabledAfter)
	}

	p.mu.Lock()
	p.activationHook = func(*pluginlife.Run) {
		close(secondEntered)
		<-releaseSecond
	}
	p.mu.Unlock()
	reloadB := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reloadB <- a.post(managementauth.WithLocalAdmin(t.Context()), reloadCommand(enabledAfter), "")
	}()
	select {
	case <-secondEntered:
	case w := <-reloadB:
		t.Fatalf("new reload was rejected by stale cancellation reservation: %d: %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("new reload did not reach activation")
	}
	p.mu.Lock()
	reserved := p.preparing[plugins.Bundled] != nil
	p.mu.Unlock()
	if !reserved {
		t.Fatal("new reload reservation is missing while activation is paused")
	}

	releaseHookOnce()
	oldResp := make(chan *httptest.ResponseRecorder, 1)
	select {
	case w := <-reloadA:
		oldResp <- w
	case <-time.After(5 * time.Second):
		t.Fatal("old reload did not finish after deferred release")
	}
	if w := <-oldResp; w.Code != http.StatusConflict {
		t.Fatalf("old canceled reload returned %d, want 409: %s", w.Code, w.Body.String())
	}
	p.mu.Lock()
	stillReserved := p.preparing[plugins.Bundled] != nil
	p.mu.Unlock()
	if !stillReserved {
		t.Fatal("old reload deferred cleanup deleted the newer reservation")
	}

	releaseSecondOnce()
	select {
	case w := <-reloadB:
		if w.Code != http.StatusOK {
			t.Fatalf("new reload returned %d: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new reload did not finish")
	}
	p.mu.Lock()
	left := p.preparing[plugins.Bundled]
	p.mu.Unlock()
	if left != nil {
		t.Fatal("new reload reservation was not released")
	}
	status, ok := graph.Status(plugins.Bundled)
	if !ok || status.State != pluginlife.Active || !status.Enabled {
		t.Fatalf("new reload did not publish active generation: %+v %t", status, ok)
	}
	a.checkDialogue("allowed", "fixture-echo", nil)
}
