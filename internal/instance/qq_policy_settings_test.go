package instance

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/qqextend"
	settingssvc "github.com/GuaiZai233/FrostAgent/internal/service/settings"
	"github.com/GuaiZai233/FrostAgent/internal/testutil/sqlfault"
)

func TestSQLSingleQQPolicyWriteHandlesCommitLoss(t *testing.T) {
	for _, tc := range []struct {
		name, method, key, triggerEvent string
		failReadback                    bool
	}{
		{"update without readback", "UpdateEnvVar", qqextend.TargetGroupsKey, "UPDATE", true},
		{"delete without readback", "DeleteEnvVar", qqextend.TargetUsersKey, "DELETE", true},
		{"update with readback", "UpdateEnvVar", qqextend.TargetGroupsKey, "UPDATE", false},
		{"delete with readback", "DeleteEnvVar", qqextend.TargetUsersKey, "DELETE", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testManager(t)
			info := create(t, m, "Synthetic policy")
			runtime := m.instances[info.ID].runtime
			config := runtime.Scope.Config
			write := func(method, key, value string) *httptest.ResponseRecorder {
				return rpc(t, m, info.ID, "SettingsService/"+method, fmt.Sprintf(`{"key":%q,"value":%q}`, key, value), false)
			}

			const target = "42"
			if response := write("UpdateEnvVar", tc.key, target); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) || config.Get(tc.key) != target {
				t.Fatalf("initial grant failed: %d %s", response.Code, response.Body)
			}
			persisted := m.db.SQL
			// Migration v23 renames global tokens only, leaving instance rows intact.
			retiredKeys := []string{"MCP_CONTROL_TOKEN", "mcp_control_token"}
			if !tc.failReadback {
				for _, key := range retiredKeys {
					if _, err := persisted.Exec(`INSERT INTO settings (scope, instance_id, key, value)
						VALUES ('instance', ?, ?, 'synthetic-retired-value')`, info.ID, key); err != nil {
						t.Fatal(err)
					}
				}
			}
			fault := sqlfault.Install(t, m.db, filepath.Join(m.root, "frostagent.db"))
			fault.FailReadback = tc.failReadback

			if response := write("UpdateEnvVar", "BOT_NAME", "Synthetic Bot"); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) || config.Get("BOT_NAME") != "Synthetic Bot" || fault.Commits.Load() != 0 {
				t.Fatalf("unrelated setting failed or used a transaction: %d %s", response.Code, response.Body)
			}
			if _, err := m.db.SQL.Exec(fmt.Sprintf(`CREATE TRIGGER reject_policy BEFORE %s ON settings
				WHEN OLD.key = %q BEGIN SELECT RAISE(ABORT, 'synthetic statement failure'); END`, tc.triggerEvent, tc.key)); err != nil {
				t.Fatal(err)
			}
			response := write(tc.method, tc.key, "")
			if response.Code != http.StatusOK || response.Header().Get(settingssvc.WriteStateHeader) != "" || !strings.Contains(response.Body.String(), "synthetic statement failure") {
				t.Fatalf("statement failure was not definite: %d %s", response.Code, response.Body)
			}
			if err := config.Error(); err != nil || config.Get(tc.key) != target || fault.Commits.Load() != 0 {
				t.Fatalf("statement failure disturbed confirmed settings or attempted commit: %v", err)
			}
			if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_policy`); err != nil {
				t.Fatal(err)
			}

			response = write(tc.method, tc.key, "")
			if response.Code != http.StatusOK || response.Header().Get(settingssvc.WriteStateHeader) != "unknown" || !strings.Contains(response.Body.String(), instanceconfig.ErrOutcomeUnknown.Error()) || fault.Commits.Load() != 1 {
				t.Fatalf("commit loss was not reported as unknown: %d %s", response.Code, response.Body)
			}
			var value string
			err := persisted.QueryRow(`SELECT value FROM settings WHERE scope = 'instance' AND instance_id = ? AND key = ?`, info.ID, tc.key).Scan(&value)
			if tc.method == "DeleteEnvVar" && !errors.Is(err, sql.ErrNoRows) || tc.method == "UpdateEnvVar" && (err != nil || value != "") {
				t.Fatalf("expected the revocation to persist: value=%q, err=%v", value, err)
			}
			if m.instances[info.ID].runtime != runtime || m.instances[info.ID].config != config {
				t.Fatal("the instance gateway replaced the runtime or store")
			}
			if tc.failReadback {
				if err := config.Error(); !errors.Is(err, instanceconfig.ErrStateUnavailable) || config.Get(tc.key) != target {
					t.Fatalf("cached grant must stay unconfirmed after readback failure: %v", err)
				}
				if response := write(tc.method, tc.key, ""); response.Code != http.StatusServiceUnavailable || fault.Commits.Load() != 1 {
					t.Fatalf("subsequent request did not reject the unavailable state: %d %s", response.Code, response.Body)
				}
			} else {
				if err := config.Error(); err != nil || config.Get(tc.key) != "" {
					t.Fatalf("successful readback did not publish the revoked policy: %v", err)
				}
				after := config.Snapshot()
				for _, key := range retiredKeys {
					if _, exists := after[key]; exists {
						t.Fatalf("readback loaded retired setting %s", key)
					}
				}
			}
		})
	}
}
