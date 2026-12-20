package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/google/uuid"
)

func TestScheduledTasksScopedAPIAndPausedZIPRestore(t *testing.T) {
	m := testManager(t)
	const token = "synthetic-scheduled-control-token"
	m.mcpGetenv = func(k string) string {
		if k == "CONTROL_TOKEN" {
			return token
		}
		return ""
	}
	source, err := m.Create("Synthetic schedule source")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.Create("Synthetic schedule isolation")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, id, path, body string, auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/instances/"+id+scheduledtasks.Path+path, strings.NewReader(body))
		if auth {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		return w
	}
	payload := `{"name":"synthetic reminder","kind":"message","enabled":true,"cron":"0 9 * * 1-5","timezone":"Asia/Shanghai","platform":"qq","message_type":"group","target_id":"1234","content":"fixture"}`
	if w := request(http.MethodPost, source.ID, "", payload, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized create: %d %s", w.Code, w.Body)
	}
	w := request(http.MethodPost, source.ID, "", payload, true)
	var task scheduledtasks.Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); w.Code != http.StatusCreated || err != nil || task.ID == "" || task.NextRunAt == nil {
		t.Fatalf("authorized create: %d %s parse error %v", w.Code, w.Body, err)
	}
	if w := request(http.MethodGet, other.ID, "", "", true); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("task leaked between instances: %d %s", w.Code, w.Body)
	}
	when := time.Now().UTC().UnixMicro()
	if _, err := m.db.SQL.Exec(m.db.Bind(`INSERT INTO scheduled_task_runs (instance_id,task_id,id,task_revision,
		platform,adapter_id,message_type,target_id,scheduled_at,started_at,status,output)
		VALUES (?, ?, ?, 1, 'qq', '', 'group', '1234', ?, ?, 'sending', 'fixture')`), source.ID, task.ID, uuid.NewString(), when, when); err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil || decoded.ScheduledTasks == nil || len(decoded.ScheduledTasks.Tasks) != 1 || len(decoded.ScheduledTasks.Runs) != 1 {
		t.Fatalf("scheduled task ZIP decode: %+v, %v", decoded.ScheduledTasks, err)
	}
	restored, err := m.RestoreInstanceZIP("Synthetic restored schedules", archive)
	if err != nil {
		t.Fatal(err)
	}
	w = request(http.MethodGet, restored.ID, "", "", true)
	var tasks []scheduledtasks.Task
	if err := json.Unmarshal(w.Body.Bytes(), &tasks); w.Code != http.StatusOK || err != nil || len(tasks) != 1 || tasks[0].Enabled || tasks[0].NextRunAt != nil {
		t.Fatalf("restored task must not be armed: %d %s %v", w.Code, w.Body, err)
	}
	w = request(http.MethodGet, restored.ID, "/"+task.ID+"/runs", "", true)
	var runs []scheduledtasks.Run
	if err := json.Unmarshal(w.Body.Bytes(), &runs); w.Code != http.StatusOK || err != nil || len(runs) != 1 ||
		runs[0].Status != scheduledtasks.StatusUnknown || runs[0].Output != "fixture" {
		t.Fatalf("restored delivery must remain unknown with saved output: %d %s %v", w.Code, w.Body, err)
	}

	if err := m.PrepareDeletion(source.ID); err != nil {
		t.Fatal(err)
	}
	if w := request(http.MethodGet, source.ID, "", "", true); w.Code != http.StatusOK {
		t.Fatalf("list scheduled tasks before final backup: %d %s", w.Code, w.Body)
	}
	paused := task
	paused.Enabled = false
	draft, err := json.Marshal(paused)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []struct{ method, path, body string }{
		{http.MethodPost, "", payload},
		{http.MethodPut, "/" + task.ID, string(draft)},
		{http.MethodDelete, "/" + task.ID + "?revision=1", ""},
	} {
		if w := request(mutation.method, source.ID, mutation.path, mutation.body, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), ErrDeleting.Error()) {
			t.Fatalf("pending deletion accepted %s: %d %s", mutation.method, w.Code, w.Body)
		}
		if w := request(mutation.method, source.ID, mutation.path, mutation.body, false); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated deletion status exposed by %s: %d %s", mutation.method, w.Code, w.Body)
		}
	}
	if err := m.CancelDeletion(source.ID); err != nil {
		t.Fatal(err)
	}
	if w := request(http.MethodPut, source.ID, "/"+task.ID, string(draft), true); w.Code != http.StatusOK {
		t.Fatalf("ordinary stopped instance must still allow edits: %d %s", w.Code, w.Body)
	}
}

func TestScheduledPreviewAllowsPauseAndStopsWithRuntime(t *testing.T) {
	m := testManager(t)
	const token = "synthetic-preview-control-token"
	getenv := func(key string) string {
		if key == "CONTROL_TOKEN" {
			return token
		}
		return ""
	}
	info := create(t, m, "scheduled-preview")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[info.ID].runtime
	started := make(chan struct{})
	stopped := make(chan error, 1)
	service := scheduledtasks.New(m.db, info.ID, func(ctx context.Context, _ scheduledtasks.Task, _ time.Time) (scheduledtasks.Result, error) {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return scheduledtasks.Result{}, ctx.Err()
	}, nil, nil, nil)
	rt.Handler = scheduledTasksHandler(service, rt.Scope, getenv, rt.stopping)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	task, err := service.Create(ctx, scheduledtasks.Task{
		Name: "synthetic preview", Kind: "agent", Enabled: true, Cron: "0 9 * * 1-5", Timezone: "Asia/Shanghai",
		Platform: "qq", MessageType: "group", TargetID: "1234", Content: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/instances/" + info.ID + scheduledtasks.Path + "/" + task.ID
	preview := httptest.NewRequestWithContext(ctx, http.MethodPost, path+"/preview", nil)
	preview.Header.Set("Authorization", "Bearer "+token)
	previewDone := make(chan struct{})
	go func() {
		defer close(previewDone)
		m.ServeHTTP(httptest.NewRecorder(), preview)
	}()
	defer func() {
		cancel()
		<-previewDone
	}()
	select {
	case <-started:
	case <-previewDone:
		t.Fatal("preview exited before generation started")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	task.Enabled = false
	payload, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	pause := httptest.NewRequestWithContext(ctx, http.MethodPut, path, bytes.NewReader(payload))
	pause.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	m.ServeHTTP(response, pause)
	var paused scheduledtasks.Task
	if err := json.Unmarshal(response.Body.Bytes(), &paused); response.Code != http.StatusOK || err != nil || paused.Enabled || paused.NextRunAt != nil || paused.Revision <= task.Revision {
		t.Fatalf("pause during preview: %d %s %v", response.Code, response.Body, err)
	}
	if err := m.Enable(info.ID, false); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if err != context.Canceled || ctx.Err() != nil {
			t.Fatalf("preview must stop on runtime cancellation: %v (request: %v)", err, ctx.Err())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestScheduledExecutionAuthAndUnavailableJSONRegression(t *testing.T) {
	m := testManager(t)
	const token = "synthetic-scheduled-admission-token"
	m.mcpGetenv = func(key string) string {
		if key == "CONTROL_TOKEN" {
			return token
		}
		return ""
	}
	info := create(t, m, "scheduled-admission")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	taskID, runID := uuid.NewString(), uuid.NewString()
	paths := []struct {
		name string
		path string
	}{
		{"preview", "/instances/" + info.ID + scheduledtasks.Path + "/" + taskID + "/preview"},
		{"resend", "/instances/" + info.ID + scheduledtasks.Path + "/" + taskID + "/runs/" + runID + "/resend"},
	}
	request := func(path string, auth bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		if auth {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		return w
	}
	assertJSONError := func(name string, w *httptest.ResponseRecorder, status int, message string) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d (body %q)", name, w.Code, status, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s: content type %q, want JSON (body %q)", name, ct, w.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] != message {
			t.Fatalf("%s: body %q, want JSON error %q", name, w.Body.String(), message)
		}
	}
	assertRejected := func(stage string) {
		t.Helper()
		for _, item := range paths {
			assertJSONError(stage+" "+item.name+" unauthorized", request(item.path, false), http.StatusUnauthorized, "unauthorized")
			assertJSONError(stage+" "+item.name+" unavailable", request(item.path, true), http.StatusServiceUnavailable, "实例未运行")
		}
	}

	// Stop starts before scope cancellation, while plugin cleanup may still run.
	rt := m.instances[info.ID].runtime
	rt.beginStop()
	assertRejected("stopping")

	if err := m.Enable(info.ID, false); err != nil {
		t.Fatal(err)
	}
	assertRejected("stopped")

	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	for _, item := range paths {
		w := request(item.path, true)
		if w.Code == http.StatusUnauthorized || (w.Code == http.StatusServiceUnavailable && strings.Contains(w.Body.String(), "实例未运行")) {
			t.Fatalf("restarted instance rejected %s: %d %s", item.name, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("restarted %s returned non-JSON: %q %s", item.name, ct, w.Body.String())
		}
	}
}
