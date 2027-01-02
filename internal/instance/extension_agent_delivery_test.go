//go:build plugins

package instance

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/wsclient"
	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/gorilla/websocket"
)

func TestPluginScheduledTypeScriptDelivery(t *testing.T) {
	scheduledGuestDelivery(t, storage.Config{Backend: storage.SQLite})
}

func TestPostgresScheduledTypeScriptDelivery(t *testing.T) {
	scheduledGuestDelivery(t, postgresRestoreConfig(t))
}

// Use the instance's published scheduler, socket handler and dispatcher. Only
// the upstream model, read-only MCP server and OneBot peer are local fixtures.
func scheduledGuestDelivery(t *testing.T, config storage.Config) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, root := t.Context(), t.TempDir()
	var calls, guestCalls, queries, permits atomic.Int32
	connector, tool := scheduledConnector(t, func(_ context.Context, args string) string {
		if !strings.Contains(args, "today") {
			t.Error("scheduled query lost its arguments")
		}
		queries.Add(1)
		return forecastData + strings.Repeat("x", 5000)
	})
	endpoint := forecastEndpoint(t, tool.Definition.Name, &calls, &guestCalls)
	db, err := storage.OpenWithConfig(ctx, root, config)
	must(err)
	if db.Backend != config.Backend {
		t.Fatalf("unexpected backend %s", db.Backend)
	}
	global, err := instanceconfig.OpenDatabase(db, "", true)
	must(err)
	must(global.Update("SANDBOX_ENABLED", "false", false))
	var service *scheduledtasks.Service
	var client agentservice.Client
	m, err := newManager(root, global, db, managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeModels(b)
		b.mcpManager = connector
		s := initPlatform(b, wsclient.Config{}, onebot.NewDeliveryAdapter(b.Scope), core.NewDefaultDispatcher(), client.RunScheduledAgent)
		if b.enabled {
			service = s
		}
		return nil
	}))
	must(err)
	t.Cleanup(m.Close)
	id := create(t, m, "scheduled-delivery").ID
	seedInstanceOfficialCatalog(t, m, id, endpoint)
	rt := enabledRuntime(t, m, id)
	graph := rt.assembly.lifecycle
	if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil || rt.startLegacy != nil {
		t.Fatal("unexpected official agent or legacy workers")
	}
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true))
	cfg := agentFixture(t, rt, func(_ context.Context, req pluginpoc.CapabilityRequest) (string, error) {
		if req.Capability != "agent.query" || req.Operation != "authorize" || req.Input != fmt.Sprintf(`[%q]`, tool.Definition.Name) {
			return "", pluginpoc.ErrDenied
		}
		permits.Add(1)
		return "true", nil
	})
	must(m.RegisterControlledAgent(ctx, cfg))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	server := httptest.NewServer(rt.Handler)
	t.Cleanup(server.Close)
	dial := func(query string) *websocket.Conn {
		t.Helper()
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws/onebot"+query, nil)
		must(err)
		t.Cleanup(func() { _ = ws.Close() })
		return ws
	}
	dial("?mock=true")
	peer := dial("")
	waitForGeneration(t, func() bool { return rt.Onebot.ConnectionCount() == 2 && rt.Onebot.RealConnectionCount() == 1 })
	createTask := func(kind, content string, tools ...string) scheduledtasks.Task {
		t.Helper()
		at := time.Now().Add(150 * time.Millisecond)
		task, err := service.Create(ctx, scheduledtasks.Task{
			Name: "delivery", Kind: kind, Enabled: true, RunAt: &at, Timezone: "UTC",
			Platform: "qq", MessageType: "group", TargetID: "1234", Content: content, Tools: tools,
		})
		must(err)
		return task
	}
	schedule := func() scheduledtasks.Task {
		return createTask(scheduledtasks.KindAgent, "check forecast", tool.ID)
	}
	await := func(task scheduledtasks.Task, status, model string) scheduledtasks.Run {
		t.Helper()
		var run scheduledtasks.Run
		waitForGeneration(t, func() bool {
			runs, err := service.Runs(ctx, task.ID)
			must(err)
			if len(runs) == 0 {
				return false
			}
			run = runs[0]
			if len(runs) != 1 || !run.ScheduledAt.Equal(*task.RunAt) || run.FinishedAt != nil && run.Status != status {
				t.Fatalf("expected one %s run, got %+v", status, runs)
			}
			return run.Status == status
		})
		if (run.FinishedAt == nil) != (status == scheduledtasks.StatusSending) || run.Model != model {
			t.Fatalf("incorrect execution record: %+v", run)
		}
		if task.Kind == scheduledtasks.KindMessage {
			if run.Output != task.Content || run.Usage != 0 {
				t.Fatalf("unexpected fixed message: %+v", run)
			}
		} else if model == "" {
			if run.Output != "" || run.Usage != 0 {
				t.Fatalf("unexpected fallback: %+v", run)
			}
		} else if run.Output != "umbrella via "+model || run.Usage != 12 {
			t.Fatalf("incorrect saved result: %+v", run)
		}
		return run
	}
	read := func(want string) string {
		t.Helper()
		var action struct {
			Action, Echo string
			Params       struct {
				Group   int64 `json:"group_id"`
				Message []struct {
					Type string
					Data struct{ Text string }
				}
			}
		}
		must(peer.SetReadDeadline(time.Now().Add(5 * time.Second)))
		must(peer.ReadJSON(&action))
		msg := action.Params.Message
		if action.Action != "send_group_msg" || action.Echo == "" || action.Params.Group != 1234 || len(msg) != 1 || msg[0].Type != "text" || msg[0].Data.Text != want {
			t.Fatalf("unexpected action: %+v", action)
		}
		return action.Echo
	}
	ack := func(echo, status string, code int) {
		t.Helper()
		must(peer.WriteJSON(map[string]any{"echo": echo, "status": status, "retcode": code}))
	}

	first := schedule()
	echo := read("umbrella via " + modelFixtureOfficialMD)
	await(first, scheduledtasks.StatusSending, modelFixtureOfficialMD)
	ack(echo, "ok", 0)
	await(first, scheduledtasks.StatusDelivered, modelFixtureOfficialMD)

	must(graph.Disable(modelrouter.PluginID))
	adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Waiting)
	await(schedule(), scheduledtasks.StatusFailed, "")
	modelFixtureDefinition(t, m, rt, graph, endpoint, modelFixturePluginID)
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	second := schedule()
	echo = read("umbrella via " + modelFixtureTSModel)
	ack(echo, "async", 1)
	unknown := await(second, scheduledtasks.StatusUnknown, modelFixtureTSModel)

	// A resend must use the immutable saved text even with the Agent disabled.
	must(graph.Disable(cfg.Identity.PluginID))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Waiting)
	await(schedule(), scheduledtasks.StatusFailed, "")
	// A second real connection makes delivery ambiguous. The first frame after
	// recovery must be the fresh reminder, with no automatic resend.
	other := dial("")
	waitForGeneration(t, func() bool { return rt.Onebot.RealConnectionCount() == 2 })
	ambiguous := createTask(scheduledtasks.KindMessage, "ambiguous reminder")
	await(ambiguous, scheduledtasks.StatusFailed, "")
	must(other.Close())
	waitForGeneration(t, func() bool { return rt.Onebot.RealConnectionCount() == 1 })
	reminder := createTask(scheduledtasks.KindMessage, "fixed reminder")
	ack(read(reminder.Content), "ok", 0)
	await(reminder, scheduledtasks.StatusDelivered, "")
	resent := make(chan error, 1)
	go func() {
		_, err := service.Resend(ctx, second.ID, unknown.ID)
		resent <- err
	}()
	next := read(unknown.Output)
	if next == echo {
		t.Fatal("resend reused the previous ACK identifier")
	}
	ack(echo, "failed", 100) // A late response to the first send cannot reject the resend.
	ack(next, "ok", 0)
	must(<-resent)
	if delivered := await(second, scheduledtasks.StatusDelivered, modelFixtureTSModel); delivered.ID != unknown.ID {
		t.Fatal("resend created a second execution")
	}
	must(graph.Enable(ctx, cfg.Identity.PluginID))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	third := schedule()
	ack(read(unknown.Output), "failed", 100)
	await(third, scheduledtasks.StatusFailed, modelFixtureTSModel)

	last := schedule()
	read(unknown.Output)
	await(last, scheduledtasks.StatusSending, modelFixtureTSModel)
	if reqs, tokens := modelUsageTotals(t, rt); reqs != 8 || tokens != 48 || calls.Load() != 8 || guestCalls.Load() != 8 || queries.Load() != 4 || permits.Load() != 4 {
		t.Fatalf("usage=%d/%d calls=%d guest=%d queries=%d permits=%d", reqs, tokens, calls.Load(), guestCalls.Load(), queries.Load(), permits.Load())
	}
	must(m.Enable(id, false))
	interrupted := await(last, scheduledtasks.StatusUnknown, modelFixtureTSModel)
	if rt.Onebot.ConnectionCount() != 0 || rt.Engine != nil {
		t.Fatal("stopped runtime retained connections or constructed an engine")
	}
	if _, err := service.Resend(ctx, last.ID, interrupted.ID); !errors.Is(err, scheduledtasks.ErrUnavailable) {
		t.Fatalf("retired scheduler admitted a resend: %v", err)
	}
}
