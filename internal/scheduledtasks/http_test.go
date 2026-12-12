package scheduledtasks

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func httpRequest(t *testing.T, s *Service, method, path string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	switch value := body.(type) {
	case nil:
	case string:
		b = []byte(value)
	default:
		var err error
		b, err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(b))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s status=%d want=%d: %s", method, path, w.Code, want, w.Body)
	}
	if want >= 400 {
		var payload struct{ Error string }
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || payload.Error == "" {
			t.Fatalf("invalid HTTP error payload %s: %v", w.Body, err)
		}
	}
	return w
}

func TestHTTPContractAndPauseRevokedTools(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	ctx := t.Context()
	options := []ToolOption{{ID: "fixture/tool", Label: "Fixture Tool"}}
	s := New(db, fixtureInstance, nil, nil, func() []ToolOption { return options }, nil)
	s.now = func() time.Time { return fixtureTime }
	if w := httpRequest(t, s, http.MethodGet, Path, nil, http.StatusOK); strings.TrimSpace(w.Body.String()) != `[]` {
		t.Fatalf("empty tasks not a bare array: %s", w.Body)
	}
	if w := httpRequest(t, s, http.MethodGet, Path+"/tools", nil, http.StatusOK); strings.TrimSpace(w.Body.String()) != `[{"id":"fixture/tool","label":"Fixture Tool"}]` {
		t.Fatalf("tool options: %s", w.Body)
	}
	task := taskFixture()
	task.Kind, task.Tools = KindAgent, []string{"fixture/tool"}
	created := httpRequest(t, s, http.MethodPost, Path, task, http.StatusCreated)
	if err := json.Unmarshal(created.Body.Bytes(), &task); err != nil || task.ID == "" || task.NextRunAt == nil {
		t.Fatalf("create payload: %+v, %v", task, err)
	}
	item := Path + "/" + task.ID
	if w := httpRequest(t, s, http.MethodGet, item+"/runs", nil, http.StatusOK); strings.TrimSpace(w.Body.String()) != `[]` {
		t.Fatalf("empty runs not a bare array: %s", w.Body)
	}

	options = nil
	task.Enabled = false
	stale := task
	httpRequest(t, s, http.MethodPut, item, task, http.StatusOK)
	httpRequest(t, s, http.MethodPut, item, stale, http.StatusConflict)
	paused, err := s.Get(ctx, task.ID)
	if err != nil || paused.Enabled || paused.NextRunAt != nil || paused.Revision != stale.Revision+1 || !reflect.DeepEqual(paused.Tools, task.Tools) {
		t.Fatalf("pause did not preserve the selected tool IDs: %+v, %v", paused, err)
	}
	task = paused
	task.Enabled = true
	httpRequest(t, s, http.MethodPut, item, task, http.StatusBadRequest)
	task.Enabled, task.Tools = false, []string{"different/revoked"}
	httpRequest(t, s, http.MethodPut, item, task, http.StatusBadRequest)
	task.Enabled, task.Tools = true, nil
	missingRevision := task
	missingRevision.Revision = 0
	httpRequest(t, s, http.MethodPut, item, missingRevision, http.StatusBadRequest)
	httpRequest(t, s, http.MethodPut, item, task, http.StatusOK)
	fresh, err := s.Get(ctx, task.ID)
	if err != nil || !fresh.Enabled || fresh.NextRunAt == nil {
		t.Fatalf("resume after removing unavailable tool: %+v, %v", fresh, err)
	}
	deletePath := func(revision int64) string { return item + "?revision=" + strconv.FormatInt(revision, 10) }
	httpRequest(t, s, http.MethodDelete, item, nil, http.StatusBadRequest)
	conflict := httpRequest(t, s, http.MethodDelete, deletePath(task.Revision), nil, http.StatusConflict)
	var problem struct{ Code string }
	if err := json.Unmarshal(conflict.Body.Bytes(), &problem); err != nil || problem.Code != "task_conflict" {
		t.Fatalf("stale delete did not return a task conflict: %s (%v)", conflict.Body, err)
	}
	httpRequest(t, s, http.MethodDelete, deletePath(fresh.Revision), nil, http.StatusNoContent)
	httpRequest(t, s, http.MethodGet, item+"/runs", nil, http.StatusNotFound)
}

func TestCronTimesTimezoneAndBoundedInput(t *testing.T) {
	db, _, _ := testDB(t, storage.SQLite)
	s := New(db, fixtureInstance, nil, nil, nil, nil)
	s.now = func() time.Time { return time.Date(2026, 3, 7, 8, 0, 0, 0, time.UTC) }
	query := url.Values{"cron": {"30 2 * * *"}, "timezone": {"America/New_York"}}
	w := httpRequest(t, s, http.MethodGet, Path+"/times?"+query.Encode(), nil, http.StatusOK)
	var got []string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-03-09T02:30:00-04:00", "2026-03-10T02:30:00-04:00", "2026-03-11T02:30:00-04:00"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DST schedule: got %v want %v", got, want)
	}
	for _, tc := range []struct{ cron, zone string }{
		{"0 0 * * * *", "UTC"}, {"@daily", "UTC"}, {"CRON_TZ=UTC 0 0 * * *", "UTC"},
		{"0 0 31 2 *", "UTC"}, {"0 0 * * *", "Local"}, {"0 0 * * *", "Asia/NotAZone"},
	} {
		query.Set("cron", tc.cron)
		query.Set("timezone", tc.zone)
		httpRequest(t, s, http.MethodGet, Path+"/times?"+query.Encode(), nil, http.StatusBadRequest)
	}
	for _, tc := range []func(*Task){
		func(t *Task) { t.Timezone = "" },
		func(t *Task) { t.Content = "bad\u0000text" },
		func(t *Task) { t.Cron = "* * * * *\n" },
		func(t *Task) { t.RunAt = instantPtr(fixtureTime) },
		func(t *Task) { t.TargetID = "042" },
		func(t *Task) { t.TargetID = "+42" },
		func(t *Task) { t.TargetID = "9223372036854775808" },
		func(t *Task) { t.AdapterID = "different" },
		func(t *Task) { t.Platform = "different" },
		func(t *Task) { t.MessageType = "channel" },
		func(t *Task) { t.Tools = []string{"not/allowed"} },
		func(t *Task) { t.Enabled, t.Cron, t.RunAt = true, "", instantPtr(s.now().Add(-time.Second)) },
	} {
		task := taskFixture()
		tc(&task)
		httpRequest(t, s, http.MethodPost, Path, task, http.StatusBadRequest)
	}
	httpRequest(t, s, http.MethodPost, Path, `{"unexpected":true}`, http.StatusBadRequest)
	httpRequest(t, s, http.MethodPost, Path, `null`, http.StatusBadRequest)
	httpRequest(t, s, http.MethodPost, Path, `{}`+strings.Repeat(" ", maxRequestBytes)+`{}`, http.StatusRequestEntityTooLarge)
	httpRequest(t, s, http.MethodPost, Path, `{} {}`, http.StatusBadRequest)
}

func TestNativeLayoutRecognizesScheduledData(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			db, root, config := testDB(t, backend)
			ctx := t.Context()
			s := New(db, fixtureInstance, nil, nil, nil, nil)
			s.now = func() time.Time { return fixtureTime }
			task := createTask(t, s, taskFixture())
			claimTask(t, s, task.ID)
			if err := db.RequireNativeSchema(ctx, "snapshot schedules"); err != nil {
				t.Fatalf("v24 did not recognize scheduler tables: %v", err)
			}
			if _, err := db.SQL.ExecContext(ctx, `UPDATE schema_meta SET version=23 WHERE id=1`); err != nil {
				t.Fatal(err)
			}
			if err := db.RequireNativeSchema(ctx, "snapshot schedules"); err == nil || !strings.Contains(err.Error(), "unknown module table") {
				t.Fatalf("legacy native operation unexpectedly accepted scheduler data: %v", err)
			}
			if _, err := db.SQL.ExecContext(ctx, db.Bind(`UPDATE schema_meta SET version=? WHERE id=1`), storage.SchemaVersion); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if err := storage.RollbackMigrations(ctx, root, config, 23); err == nil {
				t.Fatal("populated schema rollback would discard task data")
			}
			db, err := storage.OpenWithConfig(ctx, root, config)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := New(db, fixtureInstance, nil, nil, nil, nil).Get(ctx, task.ID); err != nil {
				t.Fatalf("rollback modified the database: %v", err)
			}
		})
	}
}
