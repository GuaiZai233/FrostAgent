package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/envinject"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
)

func localSettingsRequest(method, path string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, path, body)
	request.RemoteAddr = "127.0.0.1:12345"
	return request.WithContext(managementauth.WithLocalAdmin(request.Context()))
}

func TestGlobalExtraEnvGetFiltersManagedRows(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	ctx := context.Background()
	if _, err := m.db.SQL.ExecContext(ctx, m.db.Bind(`INSERT INTO settings(scope, instance_id, key, value)
		VALUES (?, ?, ?, ?), (?, ?, ?, ?)`),
		"extra_env", "", "MCP_CONTROL_TOKEN", "synthetic-retired-value",
		"extra_env", "", "CUSTOM_ENV_KEY", "synthetic-custom-value"); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	m.ServeHTTP(response, localSettingsRequest(http.MethodGet, "/api/instances/global/extra-env", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get extra env: %d %s", response.Code, response.Body.String())
	}
	var payload struct {
		Entries []envinject.Entry `json:"entries"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Entries) != 1 || payload.Entries[0] != (envinject.Entry{
		Key: "CUSTOM_ENV_KEY", Value: "synthetic-custom-value",
	}) {
		t.Fatalf("unexpected extra env entries: %#v", payload.Entries)
	}
}

func TestGlobalExtraEnvGetOmitsManagedNameFromDatabase(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	ctx := context.Background()
	if _, err := m.db.SQL.ExecContext(ctx, m.db.Bind(`INSERT INTO settings(scope, instance_id, key, value)
		VALUES (?, ?, ?, ?), (?, ?, ?, ?)`),
		"extra_env", "", "ADMIN_TOKEN", "synthetic-retired-admin",
		"extra_env", "", "SYNTHETIC_TEST_KEY", "synthetic-neutral-value"); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	m.ServeHTTP(response, localSettingsRequest(http.MethodGet, "/api/instances/global/extra-env", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("get extra env: %d %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "ADMIN_TOKEN") || strings.Contains(response.Body.String(), "synthetic-retired-admin") {
		t.Fatalf("get extra env exposed managed key: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "SYNTHETIC_TEST_KEY") {
		t.Fatalf("get extra env omitted ordinary key: %s", response.Body.String())
	}
}

func TestSensitiveGlobalSettingsRoutesRequireControlPlaneAuth(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.global.Update("CONTROL_TOKEN", "synthetic-control-token", false); err != nil {
		t.Fatal(err)
	}
	const key = "SYNTHETIC_AUTH_PROVIDER_TOKEN"
	if err := envinject.Put(context.Background(), m.db, key, "original-secret"); err != nil {
		t.Fatal(err)
	}
	settings := backup.ExportGlobalSettings(m.global)
	replacement := map[string]string{key: "imported-secret"}
	settings.ExtraEnv = &replacement
	importBody, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/instances/global/extra-env", ""},
		{http.MethodPut, "/api/instances/global/extra-env", `{"key":"SYNTHETIC_AUTH_PROVIDER_TOKEN","value":"modified-secret"}`},
		{http.MethodDelete, "/api/instances/global/extra-env/" + key, ""},
		{http.MethodGet, "/api/instances/global/backup/settings", ""},
		{http.MethodPost, "/api/instances/global/import/settings", string(importBody)},
	}
	for _, allowRemote := range []bool{false, true} {
		if allowRemote {
			if err := m.global.Update("ALLOW_REMOTE_MCP_MANAGEMENT", "true", false); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range cases {
			for _, header := range []string{"", "Bearer incorrect-token"} {
				request := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
				request.RemoteAddr = "198.51.100.15:12345"
				if header != "" {
					request.Header.Set("Authorization", header)
				}
				response := httptest.NewRecorder()
				m.ServeHTTP(response, request)
				if response.Code != http.StatusUnauthorized ||
					response.Header().Get("Cache-Control") != "no-store" ||
					bytes.Contains(response.Body.Bytes(), []byte("original-secret")) {
					t.Fatalf("unauthed %s %s (remote=%v header=%q): %d %s", tc.method, tc.path,
						allowRemote, header, response.Code, response.Body.String())
				}
			}
		}
	}
	entries, err := envinject.List(context.Background(), m.db)
	if err != nil || len(entries) != 1 || entries[0].Value != "original-secret" {
		t.Fatalf("unauthorized mutations changed extra env: %#v %v", entries, err)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/instances/global/extra-env"},
		{http.MethodGet, "/api/instances/global/backup/settings"},
	} {
		request := httptest.NewRequest(tc.method, tc.path, nil)
		request.RemoteAddr = "198.51.100.15:12345"
		request.Header.Set("Authorization", "Bearer synthetic-control-token")
		response := httptest.NewRecorder()
		m.ServeHTTP(response, request)
		if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte("original-secret")) {
			t.Fatalf("authed %s: %d %s", tc.path, response.Code, response.Body.String())
		}
	}
	if err := m.global.Update("MCP_ENFORCE_LOCAL_TOKEN", "true", false); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	m.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/instances/global/extra-env", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("local token enforcement was bypassed: %d", response.Code)
	}
}

func TestGlobalSettingsBackupRestoresExtraEnvAndKeepsLegacyImports(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := context.Background()
	const key = "SYNTHETIC_BACKUP_PROVIDER_TOKEN"
	if err := envinject.Put(ctx, m.db, key, "exported-secret"); err != nil {
		t.Fatal(err)
	}
	export := httptest.NewRecorder()
	m.ServeHTTP(export, localSettingsRequest(http.MethodGet, "/api/instances/global/backup/settings", nil))
	if export.Code != http.StatusOK {
		t.Fatalf("export: %d %s", export.Code, export.Body.String())
	}
	var data backup.GlobalSettings
	if err := json.Unmarshal(export.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.ExtraEnv == nil || (*data.ExtraEnv)[key] != "exported-secret" {
		t.Fatal("extra environment value was not exported")
	}
	if err := envinject.Put(ctx, m.db, key, "stale-secret"); err != nil {
		t.Fatal(err)
	}
	importSettings := func(settings backup.GlobalSettings) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		m.ServeHTTP(response, localSettingsRequest(http.MethodPost, "/api/instances/global/import/settings", bytes.NewReader(body)))
		return response
	}
	if response := importSettings(data); response.Code != http.StatusOK {
		t.Fatalf("import: %d %s", response.Code, response.Body.String())
	}
	entries, err := envinject.List(ctx, m.db)
	if err != nil || len(entries) != 1 || entries[0].Value != "exported-secret" {
		t.Fatalf("extra environment was not restored: %#v %v", entries, err)
	}
	data.ExtraEnv = nil // Older global backups did not include the extra_env field.
	if err := envinject.Put(ctx, m.db, key, "current-secret"); err != nil {
		t.Fatal(err)
	}
	if response := importSettings(data); response.Code != http.StatusOK {
		t.Fatalf("legacy import: %d %s", response.Code, response.Body.String())
	}
	entries, err = envinject.List(ctx, m.db)
	if err != nil || len(entries) != 1 || entries[0].Value != "current-secret" {
		t.Fatalf("legacy import removed extra environment: %#v %v", entries, err)
	}
	if err := m.global.Update("LISTEN_ADDR", "127.0.0.1:19191", false); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"BOT_NAME", "MCP_CONTROL_TOKEN", "ADMIN_TOKEN", "admin_token"} {
		invalid := map[string]string{key: "synthetic-unwanted"}
		data.ExtraEnv = &invalid
		if response := importSettings(data); response.Code == http.StatusOK || !strings.Contains(response.Body.String(), key+" belongs to managed settings") {
			t.Errorf("managed setting %s import: %d %s", key, response.Code, response.Body.String())
		}
	}
	if m.global.Get("LISTEN_ADDR") != "127.0.0.1:19191" {
		t.Fatal("invalid extra environment changed global settings")
	}
}

func TestGlobalSettingsBackupFiltersLegacyControlTokenInExtraEnv(t *testing.T) {
	ctx := context.Background()
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.global.Update("CONTROL_TOKEN", "synthetic-current-control-token", false); err != nil {
		t.Fatal(err)
	}
	// Seed an inconsistent v23 database directly to exercise defensive export filtering.
	if err := envinject.Put(ctx, m.db, "CONTROL_TOKEN", "synthetic-persisted-extra"); err != nil {
		t.Fatal(err)
	}
	if err := envinject.Put(ctx, m.db, "CUSTOM_KEY", "synthetic-ok"); err != nil {
		t.Fatal(err)
	}

	export := httptest.NewRecorder()
	m.ServeHTTP(export, localSettingsRequest(http.MethodGet, "/api/instances/global/backup/settings", nil))
	if export.Code != http.StatusOK {
		t.Fatalf("export: %d %s", export.Code, export.Body.String())
	}
	var data backup.GlobalSettings
	if err := json.Unmarshal(export.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.ExtraEnv == nil || len(*data.ExtraEnv) != 1 || (*data.ExtraEnv)["CUSTOM_KEY"] != "synthetic-ok" {
		t.Fatal("export included a managed key or omitted the custom extra_env entry")
	}
	if strings.Contains(export.Body.String(), "synthetic-persisted-extra") {
		t.Fatal("export exposed the legacy extra_env value")
	}

	for _, tc := range []struct{ name, body string }{
		{"filtered re-export", export.Body.String()},
		{"legacy backup", `{"format_version":1,"settings":{"MCP_CONTROL_TOKEN":""},"extra_env":{"CONTROL_TOKEN":"synthetic-legacy-extra","CUSTOM_KEY":"synthetic-ok"}}`},
		{"legacy backup with lowercase key", `{"format_version":1,"settings":{},"extra_env":{"control_token":"synthetic-legacy-extra","CUSTOM_KEY":"synthetic-ok"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := envinject.Put(ctx, m.db, "CUSTOM_KEY", "synthetic-stale"); err != nil {
				t.Fatal(err)
			}
			var beforeLogID uint64
			for _, entry := range logs.General.Snapshot() {
				beforeLogID = max(beforeLogID, entry.ID)
			}
			response := httptest.NewRecorder()
			request := localSettingsRequest(http.MethodPost, "/api/instances/global/import/settings", strings.NewReader(tc.body))
			m.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("import: %d %s", response.Code, response.Body.String())
			}
			entries, err := envinject.List(ctx, m.db)
			if err != nil || len(entries) != 1 || entries[0] != (envinject.Entry{Key: "CUSTOM_KEY", Value: "synthetic-ok"}) {
				t.Fatalf("import did not restore only the custom extra_env entry: %v", err)
			}
			if m.global.Get("CONTROL_TOKEN") != "synthetic-current-control-token" {
				t.Fatal("import changed the global management token")
			}
			warned := false
			for _, entry := range logs.General.Snapshot() {
				if entry.ID <= beforeLogID {
					continue
				}
				if strings.Contains(entry.Content, "synthetic-legacy-extra") {
					t.Error("restore logged the legacy extra_env value")
				}
				warned = warned || (entry.Level == logs.WARN && strings.Contains(entry.Content, "legacy extra_env CONTROL_TOKEN"))
			}
			if strings.Contains(tc.body, "synthetic-legacy-extra") && !warned {
				t.Error("restore did not warn about dropping the legacy entry")
			}
		})
	}
}

func TestGlobalSettingsBackupRestoresExtraEnvOnApplyFailure(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := context.Background()
	const key = "SYNTHETIC_ROLLBACK_PROVIDER_TOKEN"
	if err := envinject.Put(ctx, m.db, key, "before"); err != nil {
		t.Fatal(err)
	}
	extra := map[string]string{key: "after"}
	data := backup.ExportGlobalSettings(m.global)
	data.ExtraEnv = &extra
	data.Values["WS_ALLOWED_ORIGINS"] = "https://synthetic.example"
	requestCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.SetGlobalApplyHook(func(func() error) error {
		cancel()
		return errors.New("synthetic apply failure after request cancellation")
	})
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	m.ServeHTTP(response, localSettingsRequest(http.MethodPost, "/api/instances/global/import/settings", bytes.NewReader(body)).WithContext(requestCtx))
	if response.Code == http.StatusOK || m.global.Get("WS_ALLOWED_ORIGINS") != "" {
		t.Fatalf("failed import was not rolled back: %d %s", response.Code, response.Body.String())
	}
	entries, err := envinject.List(ctx, m.db)
	if err != nil || len(entries) != 1 || entries[0].Value != "before" {
		t.Fatalf("extra environment was not rolled back: %#v %v", entries, err)
	}
}
