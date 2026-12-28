package instance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
	"github.com/gorilla/websocket"
)

// Construct a candidate for one instance with the Manager's borrowed resources.
func candidateHost(m *Manager, i *managed, config *instanceconfig.Store, enabled bool) runtimeHost {
	return runtimeHost{
		dir: m.dir(i.id), prefix: "/instances/" + i.id, wsListenAddr: instanceconfig.DefaultWSListenAddr,
		instanceID: i.id, enabled: enabled, config: config, global: m.global, logger: i.logger,
		billingClient: m.billing.Load(), mcpManager: i.mcp, mcpGetenv: m.mcpGetenv, sandboxManager: m.sandbox,
		securityController: m.security, db: m.db, settingsWriteMu: &m.settingsWriteMu,
		additionalPlugins: m.additionalPlugins,
	}
}

func TestRuntimeRealCandidateRollback(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "rollback").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	i := m.instances[id]
	active, classifier := i.runtime, m.security.Watchdog.ClassifierForInstance(id)
	if classifier == nil {
		t.Fatal("missing active classifier")
	}
	injected := errors.New("candidate fault")
	for _, boundary := range []string{"configure", "duplicate handler", "duplicate tool", "native activation"} {
		t.Run(boundary, func(t *testing.T) {
			var closed []string
			var candidate *Runtime
			var staged *pluginlife.Run
			var workerStarted atomic.Bool
			host := candidateHost(m, i, i.config, true)
			if boundary == "native activation" {
				host.additionalPlugins = func() []pluginlife.Definition {
					return []pluginlife.Definition{
						{ID: "fixture-staged", Version: "1", Source: pluginlife.Native, Activate: func(_ context.Context, run *pluginlife.Run) error {
							staged = run
							if err := run.Own(func() error { closed = append(closed, "staged"); return nil }); err != nil {
								return err
							}
							return run.Go(func(context.Context) error { workerStarted.Store(true); return nil })
						}},
						{ID: "fixture-failing", Version: "1", Source: pluginlife.Native, Activate: func(_ context.Context, run *pluginlife.Run) error {
							if err := run.Own(func() error { closed = append(closed, "failing"); return nil }); err != nil {
								return err
							}
							return injected
						}},
					}
				}
			}
			r, err := buildRuntime(host, func(b *runtimeBuild) error {
				if err := configureLegacy(b); err != nil {
					return err
				}
				candidate = b.Runtime
				b.assembly.own("fixture-first", func() error { closed = append(closed, "first"); return nil })
				b.onClose("fixture-last", func() { closed = append(closed, "last") })
				switch boundary {
				case "configure":
					return injected
				case "duplicate handler":
					b.handle("/api/skills", http.NotFoundHandler())
				case "duplicate tool":
					b.childTools = append(b.childTools, tools.StaySilentTool())
				}
				return nil
			})
			if err == nil || r != nil || candidate == nil || candidate.Scope.Context().Err() == nil {
				t.Fatalf("candidate escaped: runtime=%p err=%v", r, err)
			}
			wantClosed := []string{"last", "first"}
			switch boundary {
			case "configure", "native activation":
				if !errors.Is(err, injected) {
					t.Fatalf("wrong fault: %v", err)
				}
			case "duplicate handler":
				if !strings.Contains(err.Error(), `register runtime handler "/api/skills"`) {
					t.Fatalf("wrong handler fault: %v", err)
				}
			case "duplicate tool":
				if !strings.Contains(err.Error(), "register instance tools") {
					t.Fatalf("wrong tool fault: %v", err)
				}
			}
			if boundary == "native activation" {
				wantClosed = append([]string{"failing", "staged"}, wantClosed...)
				if staged == nil || staged.Active() || staged.Context().Err() == nil || workerStarted.Load() {
					t.Fatal("rollback retained a staged plugin or started its worker")
				}
			}
			if !slices.Equal(closed, wantClosed) {
				t.Fatalf("closed %v, expected %v", closed, wantClosed)
			}
			if i.runtime != active || active.Scope.Context().Err() != nil || m.security.Watchdog.ClassifierForInstance(id) != classifier {
				t.Fatal("candidate affected active generation")
			}
			if err := errors.Join(i.mcp.SetRuntimeActive(true), m.db.SQL.PingContext(t.Context())); err != nil {
				t.Fatalf("candidate closed Manager resources: %v", err)
			}
		})
	}
}

func TestRuntimeLateStopPreservesReplacement(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "generation").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	other := create(t, m, "independent").ID
	if err := m.Enable(other, true); err != nil {
		t.Fatal(err)
	}
	otherClassifier := m.security.Watchdog.ClassifierForInstance(other)
	i := m.instances[id]
	old := i.runtime
	classifier := m.security.Watchdog.ClassifierForInstance(id)
	for _, enabled := range []bool{false, true} {
		candidate, _, err := m.buildFresh(id, i, enabled)
		if err != nil {
			t.Fatal(err)
		}
		candidate.Stop()
		candidate.StartBackground()
		if m.security.Watchdog.ClassifierForInstance(id) != classifier {
			t.Fatal("discarding unpublished runtime removed current provider")
		}
	}
	next, config, err := m.buildFresh(id, i, true)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Stop()
	if m.security.Watchdog.ClassifierForInstance(id) != classifier {
		t.Fatal("unpublished generation replaced current provider")
	}
	// Hold an admitted call so even the first Stop returns after publication.
	release, ok := old.Scope.Enter()
	if !ok {
		t.Fatal("active generation stopped")
	}
	var stops sync.WaitGroup
	for range 12 {
		stops.Go(func() { old.StartBackground(); old.Stop(); old.StartBackground() })
	}
	<-old.Scope.Context().Done()
	i.mu.Lock()
	i.runtime, i.config = next, config
	next.StartBackground()
	i.mu.Unlock()
	release()
	stops.Wait()
	if got := m.security.Watchdog.ClassifierForInstance(id); got == classifier || got != next.classifier {
		t.Fatal("old cleanup erased replacement classifier")
	}
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	if m.security.Watchdog.ClassifierForInstance(id) != nil || i.runtime.Scope.Context().Err() == nil || !i.runtime.Engine.StartedAt.IsZero() {
		t.Fatal("disabled management runtime activated a provider or worker")
	}
	if m.security.Watchdog.ClassifierForInstance(other) != otherClassifier || m.instances[other].runtime.Scope.Context().Err() != nil {
		t.Fatal("late stop changed another instance")
	}
}

func waitForGeneration(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for generation state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRuntimeConcurrentActivationAndStop(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "activation").ID
	i := m.instances[id]
	for range 4 {
		candidate, _, err := m.buildFresh(id, i, true)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { <-start; candidate.StartBackground() })
			wg.Go(func() { <-start; candidate.Stop() })
		}
		close(start)
		wg.Wait()
		candidate.StartBackground()
		if candidate.Scope.Context().Err() == nil || m.security.Watchdog.ClassifierForInstance(id) != nil {
			t.Fatal("activation resurrected a stopped generation")
		}
	}
}

func TestRuntimeStickerStartsOnlyAfterPublication(t *testing.T) {
	for _, failActivation := range []bool{false, true} {
		name := "published"
		if failActivation {
			name = "MCP activation failed"
		}
		t.Run(name, func(t *testing.T) { exerciseRuntimePublication(t, failActivation) })
	}
}

func exerciseRuntimePublication(t *testing.T, failActivation bool) {
	m := testManager(t)
	id := create(t, m, "sticker").ID
	i := m.instances[id]
	data := []byte("synthetic sticker")
	key := sticker.HashBytes(data)
	if err := i.runtime.stickers.store.Add(key, key+".png", data); err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	var publishedAtClose bool
	if failActivation {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			http.Error(w, "unexpected dial", http.StatusServiceUnavailable)
		}))
		defer server.Close()
		for k, v := range map[string]string{"ONEBOT_WS_MODE": "forward", "ONEBOT_WS_URL": "ws" + strings.TrimPrefix(server.URL, "http")} {
			if err := i.config.Update(k, v, false); err != nil {
				t.Fatal(err)
			}
		}
		if err := i.mcp.Close(); err != nil {
			t.Fatal(err)
		}
	}
	vision := &spySecurityLLMProvider{response: `{"description":"fixture","keywords":["test"],"suspected_inappropriate":false}`}
	m.buildRuntime = func(m *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		candidate, err := buildRuntime(candidateHost(m, item, config, enabled), func(b *runtimeBuild) error {
			connection, err := wsclient.Load(b.config.Get, "ONEBOT")
			if b.enabled && err != nil {
				return err
			}
			models, err := newRuntimeModels(b)
			if err != nil {
				return err
			}
			models.vision = vision
			if err := configureLegacyAgent(b, connection, models, newRuntimeSandbox(b)); err != nil {
				return err
			}
			if failActivation {
				b.onClose("fixture-classifier", func() {
					publishedAtClose = b.classifier != nil && m.security.Watchdog.ClassifierForInstance(id) == b.classifier
				})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		// No activation-owned goroutine may be keeping the unpublished scope busy.
		idle := make(chan struct{})
		go func() { candidate.Scope.Wait(); close(idle) }()
		select {
		case <-idle:
		case <-time.After(2 * time.Second):
			candidate.Stop()
			t.Fatal("candidate already started workers")
		}
		if vision.CallCount() != 0 || len(candidate.stickers.store.Unsummarized()) != 1 {
			t.Fatal("candidate consumed pending sticker")
		}
		return candidate, nil
	}
	err := m.Enable(id, true)
	if failActivation {
		if !errors.Is(err, mcp.ErrManagerClosed) || !publishedAtClose || m.security.Watchdog.ClassifierForInstance(id) != nil {
			t.Fatalf("failed activation did not withdraw published classifier: published=%t err=%v", publishedAtClose, err)
		}
		i.runtime.StartBackground()
		if i.runtime.Scope.Context().Err() == nil || dials.Load() != 0 || vision.CallCount() != 0 || len(i.runtime.stickers.store.Unsummarized()) != 1 {
			t.Fatal("failed activation started a forward client or consumed a sticker")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	i.runtime.StartBackground()
	waitForGeneration(t, func() bool {
		entry, ok := i.runtime.stickers.store.Get(key)
		return ok && entry.Status == sticker.StatusReady
	})
	if vision.CallCount() != 1 {
		t.Fatalf("startup summaries = %d, want 1", vision.CallCount())
	}
}

func TestRuntimeDraftRollbackRestoresForwardDelivery(t *testing.T) {
	var liveA, liveB, dialsA, dialsB atomic.Int32
	pending := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		live, dials := &liveA, &dialsA
		if r.URL.Path == "/b" {
			live, dials = &liveB, &dialsB
		}
		dials.Add(1)
		live.Add(1)
		defer live.Add(-1)
		for {
			var action model.OneBotAction
			if err := conn.ReadJSON(&action); err != nil {
				return
			}
			params, _ := json.Marshal(action.Params)
			if action.Action != "send_private_msg" || !strings.Contains(string(params), r.URL.Path) {
				t.Errorf("misrouted %s action: %+v", r.URL.Path, action)
				return
			}
			if strings.Contains(string(params), "hold") {
				pending <- struct{}{}
				continue
			}
			if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]int{"message_id": 1}}); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	m := testManager(t)
	enable := func(path string) *managed {
		t.Helper()
		id := create(t, m, "forward"+path).ID
		i := m.instances[id]
		for k, v := range map[string]string{"ONEBOT_WS_MODE": "forward", "ONEBOT_WS_URL": "ws" + strings.TrimPrefix(server.URL, "http") + path} {
			if err := i.config.Update(k, v, false); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		waitForGeneration(t, i.runtime.Onebot.AwarenessReady)
		return i
	}
	a, b := enable("/a"), enable("/b")
	old, other, mcp := a.runtime, b.runtime, a.mcp
	otherClassifier := m.security.Watchdog.ClassifierForInstance(b.id)
	send := func(r *Runtime, content string) error {
		ctx, cancel := context.WithTimeout(r.Scope.Context(), 5*time.Second)
		defer cancel()
		return r.Onebot.SendConfirmed(ctx, core.OutgoingMessage{Platform: "qq", MessageType: "private", TargetID: "1", Content: content})
	}
	result := make(chan error, 1)
	old.Scope.Go(func() { result <- send(old, "/a hold") })
	select {
	case <-pending:
	case <-time.After(5 * time.Second):
		t.Fatal("old connection did not send")
	}
	before := a.config.Get("AGENT_MAX_ITERATIONS")
	var attempts []string
	var failedScope *runtimescope.Scope
	var releases int
	builder := m.buildRuntime
	m.buildRuntime = func(m *Manager, i *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		if i != a {
			return builder(m, i, config, enabled)
		}
		value := config.Get("AGENT_MAX_ITERATIONS")
		attempts = append(attempts, value)
		if value != "42" {
			return builder(m, i, config, enabled)
		}
		return buildRuntime(candidateHost(m, i, config, enabled), func(b *runtimeBuild) error {
			if err := configureLegacy(b); err != nil {
				return err
			}
			failedScope = b.Scope
			if old.Scope.Context().Err() == nil || b.Engine.MaxIterations != 42 || b.Onebot.ConnectionCount() != 0 {
				t.Error("candidate does not reflect staged configuration or old generation still running")
			}
			if err := send(other, "/b unaffected"); err != nil {
				t.Errorf("unrelated delivery failed: %v", err)
			}
			b.onClose("fixture-draft", func() { releases++ })
			return errors.New("late candidate failure")
		})
	}
	response := applySettingsDraft(m, a.id, `{"updates":[{"key":"AGENT_MAX_ITERATIONS","value":"42"},{"key":"CONTROL_TOKEN","value":"synthetic-token"}]}`)
	if response.Code == http.StatusOK || a.config.Get("AGENT_MAX_ITERATIONS") != before || m.global.Get("CONTROL_TOKEN") != "" {
		t.Fatalf("settings did not roll back: %d %s", response.Code, response.Body.String())
	}
	if len(attempts) < 2 || attempts[0] != "42" || attempts[len(attempts)-1] != before || failedScope == nil || failedScope.Context().Err() == nil || releases != 1 {
		t.Fatalf("candidate cleanup/rebuild: attempts=%v releases=%d", attempts, releases)
	}
	if err := <-result; err == nil {
		t.Fatal("unacknowledged old delivery succeeded")
	}
	if a.runtime == old || a.mcp != mcp || a.runtime.Engine.MCPManager != mcp || a.runtime.Scope.Context().Err() != nil || b.runtime != other || other.Scope.Context().Err() != nil || m.security.Watchdog.ClassifierForInstance(b.id) != otherClassifier {
		t.Fatal("rollback replaced shared resources or the wrong generation")
	}
	// The existing two-scope rollback can construct an intermediate fallback.
	// Only the final restored generation may retain a connection.
	waitForGeneration(t, func() bool { return liveA.Load() == 1 && a.runtime.Onebot.AwarenessReady() })
	if dialsA.Load() < 2 || liveB.Load() != 1 || dialsB.Load() != 1 || old.Onebot.ConnectionCount() != 0 {
		t.Fatalf("connection isolation: A=%d/%d B=%d/%d", liveA.Load(), dialsA.Load(), liveB.Load(), dialsB.Load())
	}
	if err := send(a.runtime, "/a restored"); err != nil {
		t.Fatalf("restored ACK: %v", err)
	}
}
