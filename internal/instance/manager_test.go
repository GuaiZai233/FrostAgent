package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/service/dialogue"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/gorilla/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoppedRuntimeRejectsNewInstanceLogStreams(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "stream-stop")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[info.ID]
	item.op.Lock()
	defer item.op.Unlock()
	if err := m.stop(info.ID, item); err != nil {
		t.Fatal(err)
	}
	if item.runtime == nil || item.runtime.Scope.Context().Err() == nil {
		t.Fatal("stop did not retain a cancelled runtime for the deletion window")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(
		http.MethodPost,
		"/instances/"+info.ID+"/frostagent.v1.LogService/StreamLogs",
		strings.NewReader("{}"),
	).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("new log stream entered cancelled runtime: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestInstanceLogStreamTracksRuntimeCancellationAfterAdmission(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "stream-race")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[info.ID]
	item.op.Lock()
	defer item.op.Unlock()

	body := newGatedRequestBody("\x00\x00\x00\x00\x02{}")
	released := false
	defer func() {
		if !released {
			close(body.release)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(
		http.MethodPost,
		"/instances/"+info.ID+"/frostagent.v1.LogService/StreamLogs",
		nil,
	).WithContext(ctx)
	req.Body = body
	req.ContentLength = int64(body.reader.Len())
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		response <- w
	}()
	select {
	case <-body.entered:
	case <-time.After(time.Second):
		t.Fatal("log stream request did not reach body decoding")
	}

	if err := m.stop(info.ID, item); err != nil {
		t.Fatal(err)
	}
	close(body.release)
	released = true
	select {
	case <-response:
	case <-time.After(time.Second):
		cancel()
		<-response
		t.Fatal("log stream survived captured runtime cancellation")
	}
}

func TestOverviewUsesGlobalWebSocketAddressOnRuntimeRebuild(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "address-freeze")
	assertAddress := func(manager *Manager, want string) {
		t.Helper()
		w := rpc(t, manager, info.ID, "BotStatusService/GetOverview", "{}", false)
		if w.Code != http.StatusOK {
			t.Fatalf("overview status = %d, body=%s", w.Code, w.Body.String())
		}
		var response struct {
			WSListenAddr string `json:"wsListenAddr"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.WSListenAddr != want {
			t.Fatalf("overview WS address = %q, want %q", response.WSListenAddr, want)
		}
	}

	assertAddress(m, "127.0.0.1:11023")
	if err := m.global.Update("WS_LISTEN_ADDR", ":4321", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	assertAddress(m, ":4321")

	m.Close()
	next, err := NewDatabase(m.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	assertAddress(next, ":4321")
}

func testManager(t *testing.T) *Manager {
	return testManagerWithGlobal(t, nil)
}

func testManagerWithGlobal(t *testing.T, values map[string]string) *Manager {
	t.Helper()
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	db, err := storage.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	global, err := instanceconfig.OpenDatabase(db, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := global.Update("SANDBOX_ENABLED", "false", false); err != nil {
		t.Fatal(err)
	}
	for key, value := range values {
		if err := global.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewDatabaseWithDB(root, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}
func create(t *testing.T, m *Manager, name string) Info {
	t.Helper()
	i, err := m.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestSandboxIsNamespacedPerInstanceAndRegisteredFromGlobalConfig(t *testing.T) {
	var mu sync.Mutex
	var userUUIDs []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth-Token") != "synthetic-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/status":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/sessions":
			w.WriteHeader(http.StatusCreated)
		case "/api/v1/shell/exec":
			mu.Lock()
			userUUIDs = append(userUUIDs, r.URL.Query().Get("user_uuid"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"stdout":"ok","stderr":"","exit_code":0,"timed_out":false,"duration_ms":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gateway.Close()

	m := testManagerWithGlobal(t, map[string]string{
		"SANDBOX_ENABLED": "true", "SANDBOX_BASE_URL": gateway.URL,
		"SANDBOX_AUTH_TOKEN": "synthetic-token", "SANDBOX_SESSION_NAMESPACE": "frostagent-test",
	})

	a := create(t, m, "sandbox-a")
	b := create(t, m, "sandbox-b")
	ctx := llm.WithRunContext(context.Background(), llm.RunContext{SessionID: "shared-session"})
	for _, id := range []string{a.ID, b.ID, a.ID} {
		tool, ok := m.instances[id].runtime.Engine.ToolRegistry["execute_command"]
		if !ok {
			t.Fatalf("instance %s does not expose execute_command", id)
		}
		executor, ok := tool.(interface {
			ExecuteContext(context.Context, string) (string, error)
		})
		if !ok {
			t.Fatalf("instance %s execute_command is not context-aware", id)
		}
		if _, err := executor.ExecuteContext(ctx, `{"command":"printf ok"}`); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	got := append([]string(nil), userUUIDs...)
	mu.Unlock()
	if len(got) != 3 || got[0] == "" || got[0] == got[1] || got[0] != got[2] {
		t.Fatalf("sandbox UUID isolation/stability failed: %v", got)
	}
	tool := m.instances[a.ID].runtime.Engine.ToolRegistry["execute_command"]
	executor := tool.(interface {
		ExecuteContext(context.Context, string) (string, error)
	})
	m.sandbox.SetEnabled(false)
	result, err := executor.ExecuteContext(ctx, `{"command":"printf disabled"}`)
	if err != nil || !strings.Contains(result, "已被禁用") {
		t.Fatalf("disabled sandbox result = %q, %v", result, err)
	}
	m.sandbox.SetEnabled(true)
	if _, err := executor.ExecuteContext(ctx, `{"command":"printf enabled"}`); err != nil {
		t.Fatalf("re-enabled sandbox failed without instance restart: %v", err)
	}

	disabled := testManager(t)
	disabledInfo := create(t, disabled, "sandbox-disabled")
	disabledTool, ok := disabled.instances[disabledInfo.ID].runtime.Engine.ToolRegistry["execute_command"]
	if !ok {
		t.Fatal("execute_command must remain registered while SANDBOX_ENABLED is false")
	}
	disabledExecutor := disabledTool.(interface {
		ExecuteContext(context.Context, string) (string, error)
	})
	result, err = disabledExecutor.ExecuteContext(ctx, `{"command":"printf disabled"}`)
	if err != nil || !strings.Contains(result, "已被禁用") {
		t.Fatalf("initially disabled sandbox result = %q, %v", result, err)
	}
}

func TestMCPIsIsolatedPerInstanceAndHasNoRootEndpoint(t *testing.T) {
	m := testManager(t)
	req := localSettingsRequest(
		http.MethodPost,
		"/frostagent.v1.MCPService/ListMCPServers",
		strings.NewReader("{}"),
	)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("root MCP endpoint status = %d, want 404", w.Code)
	}

	a := create(t, m, "mcp-a")
	b := create(t, m, "mcp-b")
	if m.instances[a.ID].mcp == m.instances[b.ID].mcp {
		t.Fatal("instances share an MCP manager")
	}
	for _, info := range []Info{a, b} {
		runtime := m.instances[info.ID].runtime
		if runtime == nil || runtime.Engine.MCPManager != m.instances[info.ID].mcp {
			t.Fatalf("instance %s runtime does not use its own MCP manager", info.ID)
		}
	}

	req = localSettingsRequest(
		http.MethodPost,
		"/instances/"+a.ID+"/frostagent.v1.MCPService/AddMCPServer",
		strings.NewReader(`{"id":"only-a","name":"Only A","enabled":false,"transportType":"stdio","command":"synthetic"}`),
	)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add MCP server status = %d: %s", w.Code, w.Body.String())
	}
	if _, ok := m.instances[a.ID].mcp.GetServer("only-a"); !ok {
		t.Fatal("instance A did not retain its MCP server")
	}
	if _, ok := m.instances[b.ID].mcp.GetServer("only-a"); ok {
		t.Fatal("instance B observed instance A MCP server")
	}
	m.Close()
	restarted, err := NewDatabase(m.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if _, ok := restarted.instances[a.ID].mcp.GetServer("only-a"); !ok {
		t.Fatal("instance A MCP configuration was not restored after restart")
	}
	if _, ok := restarted.instances[b.ID].mcp.GetServer("only-a"); ok {
		t.Fatal("instance B loaded instance A MCP configuration after restart")
	}
}

func TestInstanceMCPAuthUsesCurrentSQLSettings(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "mcp-auth")
	if err := m.global.Update("MCP_CONTROL_TOKEN", "synthetic-control-token", false); err != nil {
		t.Fatal(err)
	}
	if err := m.global.Update("MCP_ENFORCE_LOCAL_TOKEN", "true", false); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(
		http.MethodPost,
		"/instances/"+info.ID+"/frostagent.v1.MCPService/ListMCPServers",
		strings.NewReader("{}"),
	)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("MCP ignored updated token policy: %d %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, req.URL.String(), strings.NewReader("{}"))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer synthetic-control-token")
	w = httptest.NewRecorder()
	m.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized MCP request: %d %s", w.Code, w.Body.String())
	}
}

func rpc(t *testing.T, m *Manager, id, method, body string, includeGeneral bool) *httptest.ResponseRecorder {
	t.Helper()
	prefix := ""
	if id != "" {
		prefix = "/instances/" + id
	}
	req := httptest.NewRequest("POST", prefix+"/frostagent.v1."+method, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if includeGeneral {
		req.Header.Set("X-FrostAgent-Log-Source", "control-plane")
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	return w
}
func TestEmptyControlPlaneAndNameSequence(t *testing.T) {
	m := testManager(t)
	list, next := m.List()
	if len(list) != 0 || next != 1 {
		t.Fatal(list, next)
	}
	first := create(t, m, "")
	if first.Name != "实例1" || first.Enabled || !idPattern.MatchString(first.ID) {
		t.Fatal(first)
	}
	if _, err := m.Create("实例1"); err == nil {
		t.Fatal("duplicate accepted")
	}
	if err := m.Rename(first.ID, " renamed "); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("RENAMED"); err == nil {
		t.Fatal("case insensitive duplicate accepted")
	}
	if err := deleteSQLInstance(m, first.ID); err != nil {
		t.Fatal(err)
	}
	list, _ = m.List()
	if len(list) != 0 {
		t.Fatal(list)
	}
	second := create(t, m, "")
	if second.Name != "实例2" || second.ID == first.ID {
		t.Fatal(second)
	}
	w := rpc(t, m, "", "LogService/ListLogs", "{}", false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestSettingsMemoryLogsAndMediaIsolation(t *testing.T) {
	m := testManager(t)
	a := create(t, m, "a")
	b := create(t, m, "b")
	w := rpc(t, m, a.ID, "SettingsService/UpdateEnvVar", `{"key":"BOT_NAME","value":"only-a"}`, false)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	if m.instances[a.ID].config.Get("BOT_NAME") != "only-a" || m.instances[b.ID].config.Get("BOT_NAME") == "only-a" {
		t.Fatal("settings leaked")
	}
	w = rpc(t, m, a.ID, "MemoryService/AddMemory", `{"owner":"test_owner","content":"instance-a-only"}`, false)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
	w = rpc(t, m, b.ID, "MemoryService/ListMemories", "{}", false)
	if strings.Contains(w.Body.String(), "instance-a-only") {
		t.Fatal("memory leaked")
	}
	full := strings.Repeat("隔离", 220)
	m.instances[a.ID].logger.LLMRequest(full)
	m.instances[b.ID].logger.Info(logs.SYSTEM, "only-b-log")
	w = rpc(t, m, a.ID, "LogService/ListLogs", "{}", false)
	if !strings.Contains(w.Body.String(), full) || strings.Contains(w.Body.String(), "only-b-log") {
		t.Fatal("log isolation or full content broken", w.Body.String())
	}
	w = rpc(t, m, a.ID, "LogService/ListLogs", "{}", true)
	if strings.Contains(w.Body.String(), "only-b-log") {
		t.Fatal("General leaked peer logs")
	}
	w = rpc(t, m, "", "LogService/ListLogs", "{}", false)
	if strings.Contains(w.Body.String(), full) {
		t.Fatal("instance logs reached General")
	}
	for _, path := range []string{"/instances/" + b.ID + "/api/sticker/missing/image", "/instances/" + b.ID + "/api/log-images/missing"} {
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 404 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
}
func configureRouter(t *testing.T, m *Manager, id, url string) {
	t.Helper()
	catalog := modelrouter.NewSQL(m.db, "")
	cfg := catalog.Draft()
	eid, mid := "endpoint_test_"+id, "model_mock_"+id
	cfg.Endpoints = append(cfg.Endpoints, modelrouter.Endpoint{ID: eid, DisplayName: "mock", BaseURL: url, Enabled: true, APIKeySource: modelrouter.APIKeyStorageManual, APIKeyRef: "endpoint/" + eid})
	cfg.Models = append(cfg.Models, modelrouter.Model{ID: mid, DisplayName: "mock", EndpointID: eid, UpstreamModel: "mock", Enabled: true})
	if err := catalog.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.SetDraftEndpointSecret(eid, "synthetic-test-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	router := m.instances[id].runtime.Engine.ModelRouter
	routes := router.Draft()
	routes.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: mid}
	if err := router.SaveDraft(routes); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatal(err)
	}
}

func deleteSQLInstance(m *Manager, id string) error {
	if err := m.PrepareDeletion(id); err != nil {
		return err
	}
	return m.ConfirmDeletion(id)
}

func setInvalidConnection(t *testing.T, m *Manager, id string) {
	t.Helper()
	for key, value := range map[string]string{"ONEBOT_WS_ENABLED": "true", "ONEBOT_WS_MODE": "forward", "ONEBOT_WS_URL": "not-a-websocket-url"} {
		if err := m.instances[id].config.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
}
func TestCopyPublishedSQLSettingsPreservesMemoryAndSharedCredentials(t *testing.T) {
	m := testManager(t)
	src, dst := create(t, m, "source"), create(t, m, "target")
	configureRouter(t, m, src.ID, "http://127.0.0.1:1")
	source, target := m.instances[src.ID], m.instances[dst.ID]
	if err := source.mcp.AddServer(context.Background(), mcp.ServerConfig{
		ID: "source-server", Name: "Source", Enabled: false,
		Transport: mcp.TransportConfig{Type: mcp.TransportStdio, Command: "synthetic"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := source.config.Update("BOT_NAME", "source", false); err != nil {
		t.Fatal(err)
	}
	w := rpc(t, m, dst.ID, "MemoryService/AddMemory", `{"owner":"synthetic-owner","content":"target-memory"}`, false)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatal(w.Body.String())
	}
	memories, err := backup.ExportMemories(m.db, dst.ID)
	if err != nil {
		t.Fatal(err)
	}
	catalog := modelrouter.NewSQL(m.db, "")
	draft := catalog.Draft()
	draft.Endpoints[0].DisplayName = "unpublished"
	if err := catalog.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	if err := m.Copy(dst.ID, src.ID); err != nil {
		t.Fatal(err)
	}
	copied := target.runtime.Engine.ModelRouter.Active()
	original := source.runtime.Engine.ModelRouter.Active()
	if len(copied.Endpoints) != 1 || copied.Endpoints[0].ID != original.Endpoints[0].ID || copied.Endpoints[0].DisplayName == "unpublished" {
		t.Fatal("copy changed shared provider identity or published configuration")
	}
	after, err := backup.ExportMemories(m.db, dst.ID)
	if err != nil || !reflect.DeepEqual(memories, after) {
		t.Fatalf("copy changed target memory: %v", err)
	}
	if _, ok := target.mcp.GetServer("source-server"); !ok {
		t.Fatal("SQL settings copy omitted MCP configuration")
	}
	if target.config.Get("BOT_NAME") != "source" {
		t.Fatal("settings not copied")
	}
	if err := deleteSQLInstance(m, src.ID); err != nil {
		t.Fatal(err)
	}
	credential, err := target.runtime.Engine.ModelRouter.EndpointCredential(copied.Endpoints[0].ID)
	if err != nil || credential.APIKey != "synthetic-test-secret" {
		t.Fatalf("source deletion changed shared credential: %v", err)
	}
	if _, err := os.Stat(m.dir(src.ID)); !os.IsNotExist(err) {
		t.Fatalf("deleted instance directory remains: %v", err)
	}
}

func TestCopySQLTransactionFailurePreservesTarget(t *testing.T) {
	m := testManager(t)
	source, target := create(t, m, "source"), create(t, m, "target")
	for _, info := range []Info{source, target} {
		if err := m.instances[info.ID].config.Update("BOT_NAME", info.Name, false); err != nil {
			t.Fatal(err)
		}
		w := rpc(t, m, info.ID, "DialogueService/SaveDialogues",
			fmt.Sprintf(`{"dialogues":[{"id":"example","user":"hello","preferred":%q}]}`, info.Name), false)
		if w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
	}
	before, err := backup.ExportSettings(m.db, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	persona := m.instances[target.ID].runtime.Engine.PersonaDialogue()
	// Abort after earlier settings writes to verify the SQL transaction rolls them back.
	_, err = m.db.SQL.Exec(`CREATE TRIGGER fail_copy BEFORE INSERT ON dialogues WHEN NEW.instance_id = '` + target.ID + `' BEGIN SELECT RAISE(ABORT, 'synthetic copy failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Copy(target.ID, source.ID); err == nil || !strings.Contains(err.Error(), "synthetic copy failure") {
		t.Fatalf("copy error = %v", err)
	}
	after, err := backup.ExportSettings(m.db, target.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("failed copy changed persisted settings: %v", err)
	}
	item := m.instances[target.ID]
	if item.config.Get("BOT_NAME") != target.Name || item.runtime.Engine.PersonaDialogue() != persona {
		t.Fatal("failed copy changed runtime settings")
	}
}

func TestLifecycleBusyBackendAndAutostart(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "busy")
	i := m.instances[info.ID]
	i.op.Lock()
	if err := m.Enable(info.ID, true); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	w := rpc(t, m, info.ID, "SettingsService/UpdateEnvVar", `{"key":"BOT_NAME","value":"bad"}`, false)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
	i.op.Unlock()
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	list, _ := m.List()
	if !list[0].Enabled {
		t.Fatal("zero connections must still be green")
	}
	if w = rpc(t, m, info.ID, "SettingsService/UpdateEnvVar", `{"key":"MEMORY_REFLECTION_TIMEOUT","value":"2m"}`, false); w.Code != 200 {
		t.Fatal(w.Body)
	}
	list, _ = m.List()
	if list[0].RestartRequired {
		t.Fatal("SQL settings were not applied automatically")
	}
	m.Close()
	next, err := NewDatabase(m.root)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	list, _ = next.List()
	if !list[0].Enabled {
		t.Fatal("enabled state not restored")
	}
}

func TestInstanceRestartReloadsOnlyItsSQLSettings(t *testing.T) {
	m := testManager(t)
	a, b := create(t, m, "a"), create(t, m, "b")
	for _, info := range []Info{a, b} {
		if err := m.Enable(info.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	config, err := instanceconfig.OpenDatabase(m.db, a.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Update("BOT_NAME", "database-a", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(a.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(a.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := m.instances[a.ID].runtime.Scope.Getenv("BOT_NAME"); got != "database-a" {
		t.Fatalf("A used stale settings: %q", got)
	}
	if got := m.instances[b.ID].runtime.Scope.Getenv("BOT_NAME"); got == "database-a" {
		t.Fatal("SQL reload leaked into B")
	}
}

func TestEnableRejectsInvalidSQLConnectionAndRemainsRepairable(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "invalid")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(info.ID, false); err != nil {
		t.Fatal(err)
	}
	setInvalidConnection(t, m, info.ID)
	if err := m.Enable(info.ID, true); err == nil {
		t.Fatal("invalid connection was enabled")
	}
	items, _ := m.List()
	if items[0].Enabled || items[0].Error == "" {
		t.Fatalf("invalid instance state = %+v", items[0])
	}
	item := m.instances[info.ID]
	if item.config == nil || item.runtime == nil || item.runtime.Scope.Context().Err() == nil {
		t.Fatal("missing stopped management runtime")
	}
	if err := item.config.Update("ONEBOT_WS_URL", "ws://127.0.0.1:1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
}

func TestCreateSQLRuntimeFailureRetainsRepairableInstance(t *testing.T) {
	m := testManager(t)
	builder := m.buildRuntime
	m.buildRuntime = func(*Manager, *managed, *instanceconfig.Store, bool) (*Runtime, error) {
		return nil, errors.New("synthetic initialization failure")
	}
	info, err := m.Create("repairable")
	if err != nil || info.Error == "" || info.Enabled {
		t.Fatalf("create state = %+v, %v", info, err)
	}
	records, _, err := m.db.LoadInstances(context.Background())
	if err != nil || len(records) != 1 || records[0].Error == "" {
		t.Fatalf("failed instance not persisted: %+v %v", records, err)
	}
	m.buildRuntime = builder
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	records, _, err = m.db.LoadInstances(context.Background())
	if err != nil || !records[0].Enabled || records[0].Error != "" {
		t.Fatalf("repair not persisted: %+v %v", records, err)
	}
}

func TestWebsocketSourceIsolationAndStop(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Security Gateway") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"category\":\"none\",\"risk_level\":\"none\",\"intent\":\"benign\",\"confidence\":0.99}"},"finish_reason":"stop"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"mock reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()
	m := testManager(t)
	a := create(t, m, "source")
	b := create(t, m, "peer")
	configureRouter(t, m, a.ID, upstream.URL)
	server := httptest.NewServer(m)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/instances/" + a.ID + "/ws/onebot"
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil || resp.StatusCode != 503 {
		t.Fatal("stopped handshake", err)
	}
	if err = m.Enable(a.ID, true); err != nil {
		t.Fatal(err)
	}
	if err = m.Enable(b.ID, true); err != nil {
		t.Fatal(err)
	}
	c1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	// Every real connection is probed once for the OneBot implementation name.
	for _, c := range []*websocket.Conn{c1, c2} {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var probe map[string]any
		if err = c.ReadJSON(&probe); err != nil || probe["action"] != "get_version_info" {
			t.Fatal("expected implementation probe", probe, err)
		}
		if err = c.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": probe["echo"], "data": map[string]any{"app_name": "synthetic"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = c1.WriteJSON(map[string]any{"post_type": "message", "message_type": "private", "self_id": 2, "user_id": 1, "message_id": 1, "message": []map[string]any{{"type": "text", "data": map[string]string{"text": "unique-instance-source"}}}, "sender": map[string]any{"user_id": 1, "nickname": "mock"}}); err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(5 * time.Second))
	var action map[string]any
	for {
		_, raw, err := c1.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, &action); err != nil {
			t.Fatal(err)
		}
		if action["action"] != "set_input_status" {
			if action["action"] != "send_private_msg" || !strings.Contains(string(raw), "mock reply") {
				t.Fatal(string(raw))
			}
			break
		}
		if err = c1.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action["echo"], "data": nil}); err != nil {
			t.Fatal(err)
		}
	}
	_ = c1.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action["echo"], "data": map[string]int{"message_id": 2}})
	_ = c2.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err = c2.ReadMessage(); err == nil {
		t.Fatal("reply broadcast to second source")
	}
	if m.instances[b.ID].runtime.Engine.SessionManager.Count() != 0 {
		t.Fatal("session leaked")
	}
	done := make(chan error, 1)
	go func() { done <- m.Enable(a.ID, false) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not finish")
	}
	if m.instances[a.ID].runtime.Engine.SessionManager.Count() != 0 {
		t.Fatal("mock session survived stop")
	}
	if err = deleteSQLInstance(m, a.ID); err != nil {
		t.Fatal(err)
	}
	_, resp, err = websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil || resp.StatusCode != 404 {
		t.Fatal("deleted handshake", err)
	}
}

func TestSQLCopyRuntimeFailureIsReportedAndRepairable(t *testing.T) {
	m := testManager(t)
	src, dst := create(t, m, "source"), create(t, m, "target")
	if err := m.instances[src.ID].config.Update("BOT_NAME", "copied", false); err != nil {
		t.Fatal(err)
	}
	builder := m.buildRuntime
	m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		if item.id == dst.ID {
			return nil, errors.New("synthetic runtime failure")
		}
		return builder(manager, item, config, enabled)
	}
	if err := m.Copy(dst.ID, src.ID); err == nil {
		t.Fatal("runtime failure not reported")
	}
	for _, info := range m.registry.Instances {
		if info.ID == dst.ID && (info.Enabled || info.Error == "") {
			t.Fatalf("failed copy state = %+v", info)
		}
	}
	if m.instances[dst.ID].runtime != nil {
		t.Fatal("failed copy retained a stale runtime")
	}
	m.buildRuntime = builder
	if err := m.Enable(dst.ID, true); err != nil {
		t.Fatal(err)
	}
	if m.instances[dst.ID].runtime.Scope.Getenv("BOT_NAME") != "copied" {
		t.Fatal("committed SQL settings lost after repair")
	}
}
func TestDeleteCancelsInFlightLLMWithoutResurrection(t *testing.T) {
	entered := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		<-r.Context().Done()
		cancelled <- struct{}{}
	}))
	defer upstream.Close()
	m := testManager(t)
	info := create(t, m, "in-flight")
	configureRouter(t, m, info.ID, upstream.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/instances/"+info.ID+"/ws/onebot", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.WriteJSON(map[string]any{"post_type": "message", "message_type": "private", "user_id": 1, "self_id": 2, "message_id": 1, "message": []map[string]any{{"type": "text", "data": map[string]string{"text": "wait-until-cancelled"}}}})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("LLM not reached")
	}
	done := make(chan error, 1)
	go func() { done <- deleteSQLInstance(m, info.ID) }()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("delete blocked on LLM")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream was not cancelled")
	}
	if _, err = os.Stat(m.dir(info.ID)); !os.IsNotExist(err) {
		t.Fatal("instance directory recreated", err)
	}
}
func TestMalformedInstanceDoesNotStopControlPlane(t *testing.T) {
	m := testManager(t)
	bad := create(t, m, "bad")
	good := create(t, m, "good")
	setInvalidConnection(t, m, bad.ID)
	m.Close()
	next, err := NewDatabase(m.root)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err = next.Enable(good.ID, true); err != nil {
		t.Fatal("healthy instance blocked", err)
	}
	if err = next.Enable(bad.ID, true); err == nil {
		t.Fatal("bad instance enabled")
	}
	w := rpc(t, next, bad.ID, "SettingsService/UpdateEnvVar", `{"key":"ONEBOT_WS_URL","value":"ws://127.0.0.1:1"}`, false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if err = next.Enable(bad.ID, true); err != nil {
		t.Fatal("repaired instance failed", err)
	}
}

func tombstoneInstanceForTest(t *testing.T, m *Manager, id string) {
	t.Helper()
	if err := m.PrepareDeletion(id); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	item.mu.Lock()
	runtime := item.runtime
	item.runtime = nil
	item.mu.Unlock()
	if runtime != nil {
		runtime.Stop()
	}
}

func TestDeletingTombstoneRejectsLifecycleAndCopyOperations(t *testing.T) {
	t.Run("target", func(t *testing.T) {
		m := testManager(t)
		source := create(t, m, "source")
		target := create(t, m, "target")
		tombstoneInstanceForTest(t, m, target.ID)
		if err := os.RemoveAll(m.dir(target.ID)); err != nil {
			t.Fatal(err)
		}

		for name, err := range map[string]error{
			"rename":  m.Rename(target.ID, "revived"),
			"enable":  m.Enable(target.ID, true),
			"disable": m.Enable(target.ID, false),
			"copy":    m.Copy(target.ID, source.ID),
		} {
			if !errors.Is(err, ErrDeleting) {
				t.Fatalf("%s error = %v, want ErrDeleting", name, err)
			}
		}
		if m.instances[target.ID].runtime != nil {
			t.Fatal("deleting target runtime was recreated")
		}
		if _, err := os.Stat(m.dir(target.ID)); !os.IsNotExist(err) {
			t.Fatalf("deleting target directory was recreated: %v", err)
		}
		if err := m.ConfirmDeletion(target.ID); err != nil {
			t.Fatalf("retry delete was rejected: %v", err)
		}
	})

	t.Run("source", func(t *testing.T) {
		m := testManager(t)
		source := create(t, m, "source")
		target := create(t, m, "target")
		before := m.instances[target.ID].config.Snapshot()
		tombstoneInstanceForTest(t, m, source.ID)
		if err := os.RemoveAll(m.dir(source.ID)); err != nil {
			t.Fatal(err)
		}

		if err := m.Copy(target.ID, source.ID); !errors.Is(err, ErrDeleting) {
			t.Fatalf("copy source error = %v, want ErrDeleting", err)
		}
		if m.instances[source.ID].runtime != nil {
			t.Fatal("deleting source runtime was recreated")
		}
		after := m.instances[target.ID].config.Snapshot()
		if !reflect.DeepEqual(after, before) {
			t.Fatal("target settings changed after rejecting deleting source")
		}
		if _, err := os.Stat(m.dir(source.ID)); !os.IsNotExist(err) {
			t.Fatalf("deleting source directory was recreated: %v", err)
		}
	})
}

func TestControlPlaneLogsRemainAvailableForDeletingInstance(t *testing.T) {
	logs.General.Clear()
	t.Cleanup(logs.General.Clear)
	m := testManager(t)
	info := create(t, m, "deleting")
	tombstoneInstanceForTest(t, m, info.ID)
	logs.General.Info(logs.HTTP, "delete-failure-diagnostic")

	w := rpc(t, m, "", "LogService/ListLogs", "{}", true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "delete-failure-diagnostic") {
		t.Fatalf("root Control Plane logs unavailable: code=%d body=%s", w.Code, w.Body.String())
	}
	w = rpc(t, m, "", "LogService/ClearLogs", "{}", true)
	if w.Code != http.StatusOK || len(logs.General.Snapshot()) != 0 {
		t.Fatalf("root Control Plane clear unavailable: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestCloseEndsControlPlaneAndInstanceLogStreams(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "streaming")
	_, generalStream := logs.General.Subscribe(nil)
	_, instanceStream := m.instances[info.ID].logger.Subscribe(nil)
	handlerEntered := make(chan struct{})
	handlerDone := make(chan struct{})
	m.general = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(handlerEntered)
		<-r.Context().Done()
		close(handlerDone)
	})
	requestDone := make(chan struct{})
	go func() {
		m.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/frostagent.v1.LogService/StreamLogs", strings.NewReader("{}")))
		close(requestDone)
	}()
	select {
	case <-handlerEntered:
	case <-time.After(time.Second):
		t.Fatal("Control Plane stream handler did not start")
	}

	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("manager close did not complete promptly")
	}
	for name, completed := range map[string]<-chan struct{}{
		"Control Plane handler": handlerDone,
		"Control Plane request": requestDone,
	} {
		select {
		case <-completed:
		case <-time.After(time.Second):
			t.Fatalf("%s was not cancelled", name)
		}
	}
	for name, stream := range map[string]<-chan logs.LogEntry{
		"Control Plane": generalStream,
		"instance":      instanceStream,
	} {
		select {
		case _, ok := <-stream:
			if ok {
				t.Fatalf("%s log stream remained open", name)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s log stream was not ended", name)
		}
	}
}

type gatedRequestBody struct {
	reader  *strings.Reader
	entered chan struct{}
	release chan struct{}
}

func newGatedRequestBody(content string) *gatedRequestBody {
	return &gatedRequestBody{
		reader:  strings.NewReader(content),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *gatedRequestBody) Read(p []byte) (int, error) {
	select {
	case <-b.entered:
	default:
		close(b.entered)
	}
	<-b.release
	return b.reader.Read(p)
}

func (*gatedRequestBody) Close() error { return nil }

func TestCloseRejectsInstanceMCPMutationStillReadingBody(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "mcp-close-gate")
	body := newGatedRequestBody(`{"id":"late","name":"Late","enabled":false,"transportType":"stdio","command":"synthetic"}`)
	req := httptest.NewRequest(
		http.MethodPost,
		"/instances/"+info.ID+"/frostagent.v1.MCPService/AddMCPServer",
		nil,
	)
	req.Body = body
	req.ContentLength = int64(body.reader.Len())
	req.Header.Set("Content-Type", "application/json")
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		response <- w
	}()
	select {
	case <-body.entered:
	case <-time.After(time.Second):
		t.Fatal("MCP request did not begin reading its body")
	}

	closed := make(chan struct{})
	go func() {
		m.Close()
		close(closed)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		err := m.instances[info.ID].mcp.SetRuntimeActive(false)
		if errors.Is(err, mcp.ErrManagerClosed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("instance MCP manager did not close before request admission resumed")
		}
		time.Sleep(time.Millisecond)
	}

	close(body.release)
	select {
	case <-response:
	case <-time.After(time.Second):
		t.Fatal("MCP request did not finish after body release")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Control Plane close did not finish")
	}
	if _, ok := m.instances[info.ID].mcp.GetServer("late"); ok {
		t.Fatal("MCP request mutated a closed instance manager")
	}
	if _, err := os.Stat(filepath.Join(m.dir(info.ID), "mcp_servers.json")); !os.IsNotExist(err) {
		t.Fatalf("closed MCP request created a config file: %v", err)
	}
}

func TestCloseRejectsLifecycleRequestsStillReadingBodies(t *testing.T) {
	t.Run("enable", func(t *testing.T) {
		m := testManager(t)
		info := create(t, m, "stays-stopped")
		originalRuntime := m.instances[info.ID].runtime
		body := newGatedRequestBody(`{"enabled":true}`)
		req := httptest.NewRequest(http.MethodPost, "/api/instances/"+info.ID+"/enable", nil)
		req.Body = body
		req.ContentLength = int64(body.reader.Len())
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			m.ServeHTTP(w, req)
			response <- w
		}()
		select {
		case <-body.entered:
		case <-time.After(time.Second):
			t.Fatal("enable request did not begin reading its body")
		}
		m.Close()
		close(body.release)
		select {
		case w := <-response:
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("enable after close status = %d, body=%s", w.Code, w.Body.String())
			}
		case <-time.After(time.Second):
			t.Fatal("enable request did not finish after body release")
		}
		managed := m.instances[info.ID]
		if managed.runtime != originalRuntime || managed.runtime.Scope.Context().Err() == nil {
			t.Fatal("in-flight enable revived an instance after close")
		}
		items, _ := m.List()
		if len(items) != 1 || items[0].Enabled {
			t.Fatalf("instance enabled after close: %+v", items)
		}
	})

	t.Run("create", func(t *testing.T) {
		m := testManager(t)
		body := newGatedRequestBody(`{"name":"late-instance"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/instances", nil)
		req.Body = body
		req.ContentLength = int64(body.reader.Len())
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			m.ServeHTTP(w, req)
			response <- w
		}()
		select {
		case <-body.entered:
		case <-time.After(time.Second):
			t.Fatal("create request did not begin reading its body")
		}
		m.Close()
		close(body.release)
		select {
		case w := <-response:
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("create after close status = %d, body=%s", w.Code, w.Body.String())
			}
		case <-time.After(time.Second):
			t.Fatal("create request did not finish after body release")
		}
		items, _ := m.List()
		if len(items) != 0 {
			t.Fatalf("instance created after close: %+v", items)
		}
		paths, err := filepath.Glob(filepath.Join(m.root, "instance_*"))
		if err != nil || len(paths) != 0 {
			t.Fatalf("instance directory created after close: paths=%v err=%v", paths, err)
		}
	})
}

func TestLifecycleRejectsNonCanonicalIdentifiers(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "safe")
	for _, id := range []string{"../" + info.ID, info.ID + "/../../outside", info.ID + "G", info.ID + "\x00"} {
		if !errors.Is(m.Rename(id, "bad"), os.ErrNotExist) {
			t.Fatal("invalid rename ID accepted")
		}
		if !errors.Is(m.Enable(id, true), os.ErrNotExist) {
			t.Fatal("invalid enable ID accepted")
		}
		if !errors.Is(m.PrepareDeletion(id), os.ErrNotExist) {
			t.Fatal("invalid delete ID accepted")
		}
		if !errors.Is(m.Copy(info.ID, id), os.ErrNotExist) {
			t.Fatal("invalid copy source accepted")
		}
		if !errors.Is(m.Copy(id, info.ID), os.ErrNotExist) {
			t.Fatal("invalid copy target accepted")
		}
	}
	if _, err := os.Stat(m.dir(info.ID)); err != nil {
		t.Fatal("valid instance affected", err)
	}
}

func TestInstanceDialogueIsolation(t *testing.T) {
	m := testManager(t)
	a := create(t, m, "instance-a")
	b := create(t, m, "instance-b")

	saveBodyA := `{"dialogues":[{"id":"1","user":"早上好","preferred":"主人早上好呀嗷呜~"}]}`
	wA := rpc(t, m, a.ID, "DialogueService/SaveDialogues", saveBodyA, false)
	if wA.Code != http.StatusOK {
		t.Fatalf("SaveDialogues for A failed: %d %s", wA.Code, wA.Body.String())
	}

	rawA, err := dialogue.LoadPromptSQL(m.db, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawA), "主人早上好呀嗷呜~") {
		t.Fatalf("instance A SQL dialogue does not contain saved content: %s", string(rawA))
	}
	promptA := m.instances[a.ID].runtime.Engine.PersonaDialogue()
	if !strings.Contains(promptA, "主人早上好呀嗷呜~") {
		t.Fatalf("instance A Engine.PersonaDialogue() not updated: %s", promptA)
	}

	rawB, err := dialogue.LoadPromptSQL(m.db, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawB), "主人早上好呀嗷呜~") {
		t.Fatalf("instance B SQL dialogue was contaminated by instance A!")
	}
	promptB := m.instances[b.ID].runtime.Engine.PersonaDialogue()
	if strings.Contains(promptB, "主人早上好呀嗷呜~") {
		t.Fatalf("instance B Engine.PersonaDialogue() was contaminated by instance A!")
	}

	if err := m.Copy(b.ID, a.ID); err != nil {
		t.Fatalf("Copy A to B failed: %v", err)
	}
	rawBCopied, err := dialogue.LoadPromptSQL(m.db, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawBCopied), "主人早上好呀嗷呜~") {
		t.Fatalf("after Copy, instance B SQL dialogue missing cloned dialogue: %s", string(rawBCopied))
	}
	promptBCopied := m.instances[b.ID].runtime.Engine.PersonaDialogue()
	if !strings.Contains(promptBCopied, "主人早上好呀嗷呜~") {
		t.Fatalf("after Copy, instance B Engine.PersonaDialogue() missing cloned dialogue: %s", promptBCopied)
	}

	if err := deleteSQLInstance(m, a.ID); err != nil {
		t.Fatalf("Delete A failed: %v", err)
	}
	var remaining int
	if err := m.db.SQL.QueryRow("SELECT COUNT(*) FROM dialogues WHERE instance_id = ?", a.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("deleted instance dialogue rows = %d, err=%v", remaining, err)
	}
	peer, err := dialogue.LoadPromptSQL(m.db, b.ID)
	if err != nil || !strings.Contains(peer, "主人早上好呀嗷呜~") {
		t.Fatalf("peer dialogue affected by deletion: %v", err)
	}
}

func TestDefaultSendMessage_RoutingAndLifecycle(t *testing.T) {
	m := testManager(t)
	inst1 := create(t, m, "msg-inst-1")
	if err := m.instances[inst1.ID].config.Update("FROSTAGENT_API_KEY", "test-auth-token-xyz", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(inst1.ID, true); err != nil {
		t.Fatal(err)
	}
	inst2 := create(t, m, "msg-inst-2")
	if err := m.instances[inst2.ID].config.Update("FROSTAGENT_API_KEY", "test-auth-token-xyz", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(inst2.ID, true); err != nil {
		t.Fatal(err)
	}

	sendReq := func(queryID, headerID, bodyJSON string) *httptest.ResponseRecorder {
		url := "/api/v1/messages/send"
		if queryID != "" {
			url += "?instance_id=" + queryID
		}
		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-auth-token-xyz")
		if headerID != "" {
			req.Header.Set("X-Instance-ID", headerID)
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		return w
	}

	// 1. Route via body instance_id to inst2
	bodyInst2 := fmt.Sprintf(`{"instance_id":%q,"platform":"onebot","target_id":"12345","content":"hi"}`, inst2.ID)
	w := sendReq("", "", bodyInst2)
	// Because no ws connection is attached to inst2's onebot adapter, dispatch fails with 502 Bad Gateway
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway from adapter dispatch, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "onebot") {
		t.Fatalf("expected onebot adapter error in body, got: %s", w.Body.String())
	}

	// 2. Non-existent instance in body -> 404 Not Found
	w = sendReq("", "", `{"instance_id":"00000000","platform":"onebot","target_id":"12345","content":"hi"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-existent instance, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Lifecycle gate test: when instance op lock is held, requests to that instance must be rejected with 409 Busy
	item2 := m.instances[inst2.ID]
	item2.op.Lock()
	w = sendReq(inst2.ID, "", `{"platform":"onebot","target_id":"12345","content":"hi"}`)
	item2.op.Unlock()
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when instance is busy, got %d: %s", w.Code, w.Body.String())
	}

	// 4. When instance is disabled, it should not accept messages
	if err := m.Enable(inst2.ID, false); err != nil {
		t.Fatal(err)
	}
	w = sendReq(inst2.ID, "", `{"platform":"onebot","target_id":"12345","content":"hi"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for disabled instance, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDefaultSendMessage_ConcurrentDisableNoDeadlock(t *testing.T) {
	m := testManager(t)
	inst := create(t, m, "msg-deadlock-test")
	if err := m.instances[inst.ID].config.Update("FROSTAGENT_API_KEY", "deadlock-test-token", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(inst.ID, true); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	// Goroutine 1: toggles enable/disable (triggers i.mu.Lock -> m.update/m.mu.Lock)
	wg.Add(1)
	go func() {
		defer wg.Done()
		state := false
		for {
			select {
			case <-ctx.Done():
				return
			default:
				_ = m.Enable(inst.ID, state)
				state = !state
				runtime.Gosched()
			}
		}
	}()

	// Goroutines 2..5: concurrently hit global send endpoint (triggers handleDefaultSendMessage)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
					req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send", strings.NewReader(`{"platform":"onebot","target_id":"123","content":"ping"}`))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer deadlock-test-token")
					w := httptest.NewRecorder()
					m.ServeHTTP(w, req)
					runtime.Gosched()
				}
			}
		}()
	}

	// Let the race run for 1 second under load
	time.Sleep(1 * time.Second)
	cancel()
	wg.Wait()
}

func TestDefaultSendMessage_ConcurrentSendSharedLifecycleLock(t *testing.T) {
	m := testManager(t)
	inst := create(t, m, "msg-concurrent-send")
	if err := m.instances[inst.ID].config.Update("FROSTAGENT_API_KEY", "test-auth-token-xyz", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(inst.ID, true); err != nil {
		t.Fatal(err)
	}

	// Verify concurrent send requests on the same instance can all enter handler without 409
	const concurrency = 10
	var wg sync.WaitGroup
	codes := make([]int, concurrency)
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send?instance_id="+inst.ID, strings.NewReader(`{"platform":"onebot","target_id":"12345","content":"concurrent"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer test-auth-token-xyz")
			w := httptest.NewRecorder()
			m.ServeHTTP(w, req)
			codes[idx] = w.Code
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code == http.StatusConflict {
			t.Fatalf("goroutine %d received unexpected 409 Conflict: concurrent sends must acquire shared RLock", i)
		}
		// Expect 502 Bad Gateway because onebot adapter has no ws connection, confirming it entered the handler
		if code != http.StatusBadGateway {
			t.Fatalf("goroutine %d expected 502 (entered handler), got %d", i, code)
		}
	}

	// Verify that while lifecycle writer lock i.op.Lock() is held, send is rejected with 409 Conflict
	item := m.instances[inst.ID]
	item.op.Lock()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/send?instance_id="+inst.ID, strings.NewReader(`{"platform":"onebot","target_id":"12345","content":"blocked"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-auth-token-xyz")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	item.op.Unlock()

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when i.op.Lock is held, got %d: %s", w.Code, w.Body.String())
	}
}

func TestConcurrentDialogueUpdatesAndReads(t *testing.T) {
	m := testManager(t)
	inst := create(t, m, "race-dialogue")
	engine := m.instances[inst.ID].runtime.Engine

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"dialogues":[{"id":"%d","user":"hi","preferred":"hello %d"}]}`, idx, idx)
			rpc(t, m, inst.ID, "DialogueService/SaveDialogues", body, false)
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = engine.PersonaDialogue()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()
}

func TestInstanceSystemPromptIsolation(t *testing.T) {
	m := testManager(t)
	a := create(t, m, "instance-a")
	b := create(t, m, "instance-b")

	// 1. Initial template verification: both instances receive default SYSTEM_PROMPT.
	const defaultPrompt = "你是一个乐于助人的助手。"
	if got := m.instances[a.ID].config.Get("SYSTEM_PROMPT"); got != defaultPrompt {
		t.Fatalf("instance A default SYSTEM_PROMPT mismatch: got %q, want %q", got, defaultPrompt)
	}
	if got := m.instances[b.ID].config.Get("SYSTEM_PROMPT"); got != defaultPrompt {
		t.Fatalf("instance B default SYSTEM_PROMPT mismatch: got %q, want %q", got, defaultPrompt)
	}
	if got := m.instances[a.ID].runtime.Scope.Getenv("SYSTEM_PROMPT"); got != defaultPrompt {
		t.Fatalf("instance A runtime scope default SYSTEM_PROMPT mismatch: got %q, want %q", got, defaultPrompt)
	}

	// 2. Update instance A via SettingsService/UpdateEnvVar with multiline prompt.
	const customPromptA = "你是实例A的专属助手\n请严格遵守A的人设设定。"
	updateBodyA := fmt.Sprintf(`{"key":"SYSTEM_PROMPT","value":%q}`, customPromptA)
	wA := rpc(t, m, a.ID, "SettingsService/UpdateEnvVar", updateBodyA, false)
	if wA.Code != http.StatusOK || !strings.Contains(wA.Body.String(), `"success":true`) {
		t.Fatalf("UpdateEnvVar for A failed: code=%d body=%s", wA.Code, wA.Body.String())
	}

	// 3. Verify instance A reflects the new prompt in config, scope, and persisted SQL settings.
	if got := m.instances[a.ID].config.Get("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("instance A config SYSTEM_PROMPT not updated: got %q", got)
	}
	if got := m.instances[a.ID].runtime.Scope.Getenv("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("instance A runtime Scope.Getenv(SYSTEM_PROMPT) not hot-reloaded: got %q", got)
	}
	persisted, err := instanceconfig.OpenDatabase(m.db, a.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := persisted.Get("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("persisted SYSTEM_PROMPT = %q", got)
	}

	// 4. Verify instance B and global config are completely isolated from instance A's mutation.
	if got := m.instances[b.ID].config.Get("SYSTEM_PROMPT"); got != defaultPrompt {
		t.Fatalf("instance B config contaminated: got %q, want %q", got, defaultPrompt)
	}
	if got := m.instances[b.ID].runtime.Scope.Getenv("SYSTEM_PROMPT"); got != defaultPrompt {
		t.Fatalf("instance B runtime Scope contaminated: got %q, want %q", got, defaultPrompt)
	}
	if got := m.global.Get("SYSTEM_PROMPT"); got != "" {
		t.Fatalf("global store contaminated with SYSTEM_PROMPT: %q", got)
	}

	// 5. Test Copy: cloning A to B should propagate A's custom SYSTEM_PROMPT into B.
	if err := m.Copy(b.ID, a.ID); err != nil {
		t.Fatalf("Copy A to B failed: %v", err)
	}
	if got := m.instances[b.ID].config.Get("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("after Copy, instance B config missing cloned prompt: got %q, want %q", got, customPromptA)
	}
	if got := m.instances[b.ID].runtime.Scope.Getenv("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("after Copy, instance B runtime Scope missing cloned prompt: got %q, want %q", got, customPromptA)
	}

	// 6. Test Delete: deleting instance A should not affect instance B's prompt.
	if err := deleteSQLInstance(m, a.ID); err != nil {
		t.Fatalf("Delete A failed: %v", err)
	}
	if got := m.instances[b.ID].config.Get("SYSTEM_PROMPT"); got != customPromptA {
		t.Fatalf("after Delete A, instance B prompt altered: got %q", got)
	}
}

func TestInstanceDialogueLogProvenance(t *testing.T) {
	m := testManager(t)
	a := create(t, m, "instance-a")
	b := create(t, m, "instance-b")

	genBefore := len(logs.General.Snapshot())
	aBefore := len(m.instances[a.ID].logger.Snapshot())
	bBefore := len(m.instances[b.ID].logger.Snapshot())

	saveBodyA := `{"dialogues":[{"id":"1","user":"你好","preferred":"你好喵"}]}`
	wA := rpc(t, m, a.ID, "DialogueService/SaveDialogues", saveBodyA, false)
	if wA.Code != http.StatusOK {
		t.Fatalf("SaveDialogues failed: %d %s", wA.Code, wA.Body.String())
	}

	aLogs := m.instances[a.ID].logger.Snapshot()[aBefore:]
	bLogs := m.instances[b.ID].logger.Snapshot()[bBefore:]
	genLogs := logs.General.Snapshot()[genBefore:]

	foundInA := false
	for _, entry := range aLogs {
		if strings.Contains(entry.Content, "已更新示例对话配置") {
			foundInA = true
			break
		}
	}
	if !foundInA {
		t.Fatalf("instance A logger missing dialogue update log entry: %v", aLogs)
	}

	for _, entry := range bLogs {
		if strings.Contains(entry.Content, "已更新示例对话配置") {
			t.Fatalf("instance B logger contaminated with instance A dialogue update: %v", entry)
		}
	}

	for _, entry := range genLogs {
		if strings.Contains(entry.Content, "已更新示例对话配置") {
			t.Fatalf("Control Plane logs.General contaminated with instance A dialogue update: %v", entry)
		}
	}
}

func TestSQLStartupIgnoresAndPreservesLegacyFiles(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "sql-instance")
	if err := m.instances[info.ID].config.Update("SYSTEM_PROMPT", "sql-only-sentinel", false); err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(m.root, "instances.json"), filepath.Join(m.root, "endpoint_ids.json"), filepath.Join(m.root, ".env")}
	for _, name := range []string{".env", "brain.json", "group_summaries.json", "model_router.json", "memory_catalog.json", "mcp_servers.json", "dialogue.yml", ".copy-transaction.json"} {
		paths = append(paths, filepath.Join(m.dir(info.ID), name))
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("legacy-sentinel-invalid-format"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	next, err := NewDatabase(m.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	infos, _ := next.List()
	if len(infos) != 1 || infos[0].ID != info.ID {
		t.Fatalf("legacy registry affected SQL instances: %+v", infos)
	}
	if err := next.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := next.instances[info.ID].runtime.Scope.Getenv("SYSTEM_PROMPT"); got != "sql-only-sentinel" {
		t.Fatalf("legacy files affected SQL prompt: %q", got)
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil || string(content) != "legacy-sentinel-invalid-format" {
			t.Fatalf("legacy file changed: %s: %v", path, err)
		}
	}
}

func TestRuntimesShareGlobalSecurityController(t *testing.T) {
	m := testManager(t)
	first := create(t, m, "security-a")
	second := create(t, m, "security-b")
	if err := m.Enable(first.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(second.ID, true); err != nil {
		t.Fatal(err)
	}
	engineA, err := m.Engine(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	engineB, err := m.Engine(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if engineA.Security == nil || engineA.Security != engineB.Security || engineA.Security != m.SecurityController() {
		t.Fatal("runtime engines do not share the manager security controller")
	}
	principal, err := security.NewPrincipal("eval", "client:attacker")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SecurityController().Lock(principal, "test lock"); err != nil {
		t.Fatal(err)
	}
	if err := engineA.Security.CheckAccess(principal); !errors.Is(err, security.ErrLocked) {
		t.Fatalf("engine A access=%v", err)
	}
	if err := engineB.Security.CheckAccess(principal); !errors.Is(err, security.ErrLocked) {
		t.Fatalf("engine B access=%v", err)
	}
}

func TestGlobalSettingsApplyPushesSandboxNetworkPolicyToGateway(t *testing.T) {
	var mu sync.Mutex
	var policies []bool
	status := http.StatusOK
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/network-policy" || r.Header.Get("X-Auth-Token") != "synthetic-token" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			PublicAllowed bool `json:"public_allowed"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		defer mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "down", status)
			return
		}
		policies = append(policies, body.PublicAllowed)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer gateway.Close()

	m := testManagerWithGlobal(t, map[string]string{
		"SANDBOX_ENABLED": "true", "SANDBOX_BASE_URL": gateway.URL,
		"SANDBOX_AUTH_TOKEN": "synthetic-token", "SANDBOX_ALLOW_NETWORK": "true",
		"SANDBOX_SESSION_NAMESPACE": "unique-installation",
	})
	last := func() (bool, int) {
		mu.Lock()
		defer mu.Unlock()
		if len(policies) == 0 {
			return false, 0
		}
		return policies[len(policies)-1], len(policies)
	}
	if allow, n := last(); n == 0 || !allow {
		t.Fatalf("startup must push the persisted switch, got %v (%d calls)", allow, n)
	}

	// An import/update that drops the key (default off) goes through ApplyGlobalSettings.
	if err := m.global.Update("SANDBOX_ALLOW_NETWORK", "", true); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyGlobalSettings(); err != nil {
		t.Fatal(err)
	}
	if allow, _ := last(); allow {
		t.Fatal("removing the switch must revoke public workers on the gateway")
	}

	// A gateway failure is reported to the importer and retried on the next apply.
	if err := m.global.Update("SANDBOX_ALLOW_NETWORK", "true", false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	status = http.StatusInternalServerError
	mu.Unlock()
	if err := m.ApplyGlobalSettings(); err == nil {
		t.Fatal("apply must fail when the gateway does not acknowledge the policy")
	}
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	if err := m.ApplyGlobalSettings(); err != nil {
		t.Fatal(err)
	}
	if allow, _ := last(); !allow {
		t.Fatal("retry did not deliver the policy")
	}
}
