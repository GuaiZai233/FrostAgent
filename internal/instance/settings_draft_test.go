package instance

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"google.golang.org/protobuf/encoding/protojson"
)

func applySettingsDraft(m *Manager, id, body string) *httptest.ResponseRecorder {
	request := localSettingsRequest(http.MethodPost, "/instances/"+id+"/frostagent.v1.SettingsService/UpdateEnvVars", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	m.ServeHTTP(response, request)
	return response
}

func TestSQLSettingsDraftSandboxCandidate(t *testing.T) {
	m := testManager(t)
	type policy struct {
		owner string
		allow bool
	}
	var policies []policy
	denyErr := errors.New("synthetic policy sync failure")
	failSync := true
	m.sandbox.SetNetworkPolicyApplier(func(_ context.Context, cfg sandbox.Config, allow bool) error {
		policies = append(policies, policy{cfg.Owner(), allow})
		if failSync {
			return denyErr
		}
		return nil
	})
	const previousURL = "https://sandbox.example.invalid"
	for key, value := range map[string]string{
		"SANDBOX_ENABLED": "true", "SANDBOX_BASE_URL": previousURL, "SANDBOX_AUTH_TOKEN": "synthetic-token",
		"SANDBOX_ALLOW_NETWORK": "false",
	} {
		if err := m.global.Update(key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.ApplyGlobalSettings(); !errors.Is(err, denyErr) {
		t.Fatalf("initial apply did not leave a policy to retry: %v", err)
	}
	failSync = false
	info := create(t, m, "Sandbox settings draft")
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	policies = nil

	t.Run("retry policy synchronization on an unchanged setting", func(t *testing.T) {
		response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"SANDBOX_ALLOW_NETWORK","value":"false"}]}`)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
			t.Fatalf("retry failed: %d %s", response.Code, response.Body)
		}
		if len(policies) != 1 || policies[0] != (policy{sandbox.DefaultSessionNamespace, false}) {
			t.Fatalf("wrong network policy on retry: %v", policies)
		}
	})
	policies = nil

	t.Run("reject invalid gateway before writing", func(t *testing.T) {
		const invalidURL = "ftp://synthetic-user:synthetic-password@gateway.example.invalid"
		response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"SANDBOX_BASE_URL","value":"`+invalidURL+`"}]}`)
		body := response.Body.String()
		if strings.Contains(body, "synthetic-user") || strings.Contains(body, "synthetic-password") || strings.Contains(body, "gateway.example.invalid") {
			t.Fatalf("validation response exposes the configured gateway URL: %s", body)
		}
		var result v1.UpdateEnvVarsResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || result.Success || result.State != "failed" || len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Message, "「沙箱网关地址」") {
			t.Fatalf("missing localized validation detail: %d %s", response.Code, body)
		}
		store, err := instanceconfig.OpenDatabase(m.db, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if store.Get("SANDBOX_BASE_URL") != previousURL || m.sandbox.Get().BaseURL != previousURL || len(policies) != 0 {
			t.Fatal("an invalid draft changed the stored settings or live gateway policy")
		}
	})

	t.Run("sync finished namespace and network switch on first save", func(t *testing.T) {
		response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"SANDBOX_ALLOW_NETWORK","value":"true"},{"key":"SANDBOX_SESSION_NAMESPACE","value":"synthetic-installation"}]}`)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
			t.Fatalf("valid draft failed on first save: %d %s", response.Code, response.Body)
		}
		if len(policies) != 1 || policies[0] != (policy{"synthetic-installation", true}) || !m.sandbox.Get().AllowNetwork {
			t.Fatalf("wrong network policy after save: %v", policies)
		}
	})
}

func TestSQLSettingsDraftSandboxRevocation(t *testing.T) {
	for _, loseDenyReply := range []bool{false, true} {
		name := "revoke before rebuilding"
		if loseDenyReply {
			name = "restore policy after a lost deny reply"
		}
		t.Run(name, func(t *testing.T) {
			m := testManager(t)
			var gatewayAllows bool
			m.sandbox.SetNetworkPolicyApplier(func(_ context.Context, _ sandbox.Config, allow bool) error {
				gatewayAllows = allow
				if !allow && loseDenyReply {
					return errors.New("synthetic gateway reply lost after applying deny")
				}
				return nil
			})
			for key, value := range map[string]string{
				"SANDBOX_ENABLED": "true", "SANDBOX_BASE_URL": "https://sandbox.example.invalid", "SANDBOX_AUTH_TOKEN": "synthetic-token",
				"SANDBOX_SESSION_NAMESPACE": "synthetic-installation", "SANDBOX_ALLOW_NETWORK": "true",
			} {
				if err := m.global.Update(key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.ApplyGlobalSettings(); err != nil || !gatewayAllows {
				t.Fatalf("fixture did not establish the allow policy: %v", err)
			}
			info := create(t, m, "Sandbox policy draft")
			builder := m.buildRuntime
			rebuilt := false
			m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
				if !loseDenyReply && config.Get("AGENT_MAX_ITERATIONS") == "42" {
					rebuilt = true
					if manager.sandbox.Get().AllowNetwork || gatewayAllows {
						t.Error("sandbox networking was still allowed at the start of the rebuild")
					}
				}
				return builder(manager, item, config, enabled)
			}
			body := `{"updates":[{"key":"SANDBOX_ALLOW_NETWORK","value":"false"},{"key":"AGENT_MAX_ITERATIONS","value":"42"}]}`
			if loseDenyReply {
				body = `{"updates":[{"key":"SANDBOX_ALLOW_NETWORK","value":"false"}]}`
			}
			response := applySettingsDraft(m, info.ID, body)
			if loseDenyReply {
				if response.Code == http.StatusOK || m.global.Get("SANDBOX_ALLOW_NETWORK") != "true" || !m.sandbox.Get().AllowNetwork || !gatewayAllows {
					t.Fatalf("rollback did not restore networking in storage, runtime and gateway: %d %s; gateway allows=%v", response.Code, response.Body, gatewayAllows)
				}
			} else if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) || !rebuilt || gatewayAllows {
				t.Fatalf("mixed draft did not complete after revocation: %d %s", response.Code, response.Body)
			}
		})
	}
}

func TestSQLSettingsDraftSandboxGatewayChangeWaitsForRebuild(t *testing.T) {
	for _, failRebuild := range []bool{true, false} {
		name := "successful rebuild"
		if failRebuild {
			name = "failed rebuild"
		}
		t.Run(name, func(t *testing.T) {
			m := testManager(t)
			type policyCall struct {
				url, owner, token string
				allow             bool
			}
			var calls []policyCall
			m.sandbox.SetNetworkPolicyApplier(func(_ context.Context, cfg sandbox.Config, allow bool) error {
				calls = append(calls, policyCall{cfg.BaseURL, cfg.Owner(), cfg.AuthToken, allow})
				return nil
			})
			const activeURL = "https://active.example.invalid"
			const candidateURL = "https://candidate.example.invalid"
			const activeOwner = "synthetic-active-owner"
			const candidateOwner = "synthetic-candidate-owner"
			const token = "synthetic-active-token"
			for key, value := range map[string]string{
				"SANDBOX_ENABLED": "true", "SANDBOX_ALLOW_NETWORK": "true", "SANDBOX_AUTH_TOKEN": token,
				"SANDBOX_BASE_URL": activeURL, "SANDBOX_SESSION_NAMESPACE": activeOwner,
			} {
				if err := m.global.Update(key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.ApplyGlobalSettings(); err != nil {
				t.Fatal(err)
			}
			initialAllow := policyCall{activeURL, activeOwner, token, true}
			if !slices.Equal(calls, []policyCall{initialAllow}) {
				t.Fatalf("fixture did not establish the active allow policy: %+v", calls)
			}
			calls = nil
			info := create(t, m, "Sandbox gateway draft")
			originalConfig := m.sandbox.Get()
			originalGlobal := m.global.Snapshot()
			originalInstance := m.instances[info.ID].config.Snapshot()
			activeDeny := policyCall{activeURL, activeOwner, token, false}
			restricted := originalConfig
			restricted.Enabled, restricted.AllowNetwork = false, false
			builder := m.buildRuntime
			rebuildAttempted := false
			m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
				if config.Get("AGENT_MAX_ITERATIONS") == "42" {
					rebuildAttempted = true
					if !slices.Equal(calls, []policyCall{activeDeny}) {
						t.Errorf("expected only active gateway revocation before the rebuild, got %+v", calls)
					}
					if got := manager.sandbox.Get(); got != restricted {
						t.Errorf("rebuild did not see the restricted active sandbox configuration: %+v", got)
					}
					if failRebuild {
						return nil, errors.New("synthetic runtime build failure")
					}
				}
				return builder(manager, item, config, enabled)
			}
			response := applySettingsDraft(m, info.ID, `{"updates":[
				{"key":"SANDBOX_ENABLED","value":"false"},
				{"key":"SANDBOX_ALLOW_NETWORK","value":"false"},
				{"key":"SANDBOX_BASE_URL","value":"`+candidateURL+`"},
				{"key":"SANDBOX_SESSION_NAMESPACE","value":"`+candidateOwner+`"},
				{"key":"AGENT_MAX_ITERATIONS","value":"42"}
			]}`)
			if !rebuildAttempted {
				t.Fatalf("draft did not reach the runtime rebuild: %d %s", response.Code, response.Body)
			}
			if !failRebuild {
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
					t.Fatalf("draft did not succeed after rebuilding: %d %s", response.Code, response.Body)
				}
				candidateDeny := policyCall{candidateURL, candidateOwner, token, false}
				if !slices.Equal(calls, []policyCall{activeDeny, candidateDeny}) {
					t.Errorf("expected candidate policy after the rebuild, got %+v", calls)
				}
				want := restricted
				want.BaseURL, want.SessionNamespace = candidateURL, candidateOwner
				if got := m.sandbox.Get(); got != want {
					t.Errorf("successful draft did not apply the candidate sandbox configuration: %+v", got)
				}
				return
			}

			if response.Code == http.StatusOK {
				t.Errorf("failed rebuild reported success: %s", response.Body)
			}
			if !slices.Equal(calls, []policyCall{activeDeny, initialAllow}) {
				t.Errorf("expected active gateway revoke and restore only, got %+v", calls)
			}
			if got := m.sandbox.Get(); got != originalConfig {
				t.Errorf("failed rebuild did not restore the live sandbox configuration: %+v", got)
			}
			for _, scope := range []struct {
				id   string
				want map[string]string
			}{{"", originalGlobal}, {info.ID, originalInstance}} {
				store, err := instanceconfig.OpenDatabase(m.db, scope.id, scope.id == "")
				if err != nil {
					t.Fatal(err)
				}
				if !maps.Equal(store.Snapshot(), scope.want) {
					t.Errorf("failed rebuild did not restore SQL settings for scope %q", scope.id)
				}
			}
			listed := rpc(t, m, info.ID, "SettingsService/ListEnvVars", `{"redactSecrets":true}`, false)
			var settings v1.ListEnvVarsResponse
			if err := protojson.Unmarshal(listed.Body.Bytes(), &settings); listed.Code != http.StatusOK || err != nil {
				t.Fatalf("could not read settings after rollback: %d %s (%v)", listed.Code, listed.Body, err)
			}
			values := map[string]string{}
			for _, setting := range settings.EnvVars {
				values[setting.Key] = setting.Value
			}
			for _, key := range []string{"SANDBOX_ENABLED", "SANDBOX_ALLOW_NETWORK", "SANDBOX_BASE_URL", "SANDBOX_SESSION_NAMESPACE"} {
				if values[key] != originalGlobal[key] {
					t.Errorf("settings RPC returned %s=%q after rollback, want %q", key, values[key], originalGlobal[key])
				}
			}
			if got, want := values["AGENT_MAX_ITERATIONS"], originalInstance["AGENT_MAX_ITERATIONS"]; got != want {
				t.Errorf("settings RPC returned AGENT_MAX_ITERATIONS=%q after rollback, want %q", got, want)
			}
		})
	}
}

func TestSQLSettingsDraftSandboxPolicyWaitsForGlobalRebuilds(t *testing.T) {
	for _, tc := range []struct {
		name                                                      string
		mixed, allowCandidate, failBuild, failDenyReply, failSync bool
	}{
		{name: "root rebuild failure", failBuild: true},
		{name: "root success"},
		{name: "mixed draft rebuild failure", mixed: true, failBuild: true},
		{name: "mixed draft success", mixed: true},
		{name: "gateway migration keeps networking enabled", allowCandidate: true},
		{name: "lost active deny acknowledgement", failDenyReply: true},
		{name: "candidate policy failure", failSync: true},
		{name: "candidate grant and rollback revoke fail", allowCandidate: true, failSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testManager(t)
			const activeURL = "https://active.example.invalid"
			const candidateURL = "https://candidate.example.invalid"
			const activeOwner = "synthetic-active-owner"
			const candidateOwner = "synthetic-candidate-owner"
			const activeToken = "synthetic-active-token"
			const candidateToken = "synthetic-candidate-token"
			const candidateTimeout = "8s"
			type policyCall struct {
				url, owner, token string
				allow             bool
			}
			activeDeny := policyCall{activeURL, activeOwner, activeToken, false}
			activeAllow := policyCall{activeURL, activeOwner, activeToken, true}
			candidatePolicy := policyCall{candidateURL, candidateOwner, candidateToken, tc.allowCandidate}
			candidateDeny := policyCall{candidateURL, candidateOwner, candidateToken, false}
			failCandidate := tc.failSync
			var calls []policyCall
			m.sandbox.SetNetworkPolicyApplier(func(_ context.Context, cfg sandbox.Config, allow bool) error {
				call := policyCall{cfg.BaseURL, cfg.Owner(), cfg.AuthToken, allow}
				calls = append(calls, call)
				if tc.failDenyReply && call == activeDeny {
					return errors.New("synthetic acknowledgement lost after active deny")
				}
				if failCandidate && cfg.BaseURL == candidateURL {
					return errors.New("synthetic candidate acknowledgement failure")
				}
				return nil
			})
			for key, value := range map[string]string{
				"SANDBOX_ENABLED": "true", "SANDBOX_ALLOW_NETWORK": "true", "SANDBOX_AUTH_TOKEN": activeToken,
				"SANDBOX_BASE_URL": activeURL, "SANDBOX_SESSION_NAMESPACE": activeOwner,
			} {
				if err := m.global.Update(key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.ApplyGlobalSettings(); err != nil || !slices.Equal(calls, []policyCall{activeAllow}) {
				t.Fatalf("fixture did not establish the active allow policy: %v %+v", err, calls)
			}
			m.SetGlobalApplyHook(func(applyRuntime func() error) error { return applyRuntime() })
			calls = nil
			first := create(t, m, "First instance")
			second := create(t, m, "Second instance")
			beforeGlobal := m.global.Snapshot()
			beforeInstance := m.instances[first.ID].config.Snapshot()
			beforeSandbox := m.sandbox.Get()
			restricted := beforeSandbox
			restricted.AllowNetwork = false
			var candidateBuilds, rollbackBuilds []string
			builder := m.buildRuntime
			m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
				if manager.global.Get("ALCYONE_TIMEOUT") != candidateTimeout {
					if manager.sandbox.Get() != beforeSandbox {
						t.Error("rollback rebuild did not see the restored sandbox configuration")
					}
					rollbackBuilds = append(rollbackBuilds, item.id)
					return builder(manager, item, config, enabled)
				}
				if !slices.Equal(calls, []policyCall{activeDeny}) || manager.sandbox.Get() != restricted {
					t.Errorf("rebuild must use the restricted active sandbox and follow only its deny call: %+v", calls)
				}
				candidateBuilds = append(candidateBuilds, item.id)
				if tc.failBuild && item.id == second.ID && len(candidateBuilds) == 2 {
					return nil, errors.New("synthetic second runtime build failure")
				}
				return builder(manager, item, config, enabled)
			}
			updates := `{"key":"SANDBOX_BASE_URL","value":"` + candidateURL + `"},
				{"key":"SANDBOX_SESSION_NAMESPACE","value":"` + candidateOwner + `"},
				{"key":"SANDBOX_AUTH_TOKEN","value":"` + candidateToken + `"},
				{"key":"ALCYONE_TIMEOUT","value":"` + candidateTimeout + `"}`
			if !tc.allowCandidate {
				updates += `,{"key":"SANDBOX_ALLOW_NETWORK","value":"false"}`
			}
			path := "/frostagent.v1.SettingsService/UpdateEnvVars"
			if tc.mixed {
				path = "/instances/" + first.ID + path
				updates += `,{"key":"BOT_NAME","value":"Synthetic hot setting"}`
			}
			request := localSettingsRequest(http.MethodPost, path, strings.NewReader(`{"updates":[`+updates+`]}`))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			m.ServeHTTP(response, request)

			both := []string{first.ID, second.ID}
			wantBuilds := both
			if tc.failBuild {
				wantBuilds = []string{first.ID, second.ID, second.ID}
			}
			if tc.failDenyReply {
				wantBuilds = nil
			}
			if !slices.Equal(candidateBuilds, wantBuilds) {
				t.Fatalf("unexpected runtime rebuild sequence (%v): %d %s", candidateBuilds, response.Code, response.Body)
			}
			if !tc.failBuild && !tc.failSync && !tc.failDenyReply {
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
					t.Fatalf("draft failed after successful rebuilds: %d %s", response.Code, response.Body)
				}
				if !slices.Equal(calls, []policyCall{activeDeny, candidatePolicy}) || len(rollbackBuilds) != 0 {
					t.Errorf("candidate policy did not follow completed rebuilds: %+v; rollback builds: %v", calls, rollbackBuilds)
				}
				want := restricted
				want.BaseURL, want.SessionNamespace, want.AuthToken = candidateURL, candidateOwner, candidateToken
				want.AllowNetwork = tc.allowCandidate
				if m.sandbox.Get() != want {
					t.Error("successful draft did not publish the candidate sandbox snapshot")
				}
				return
			}
			if response.Code == http.StatusOK {
				t.Errorf("failed draft reported success: %s", response.Body)
			}
			wantCalls := []policyCall{activeDeny, activeAllow}
			if tc.failSync {
				wantCalls = []policyCall{activeDeny, candidatePolicy, activeAllow}
				if tc.allowCandidate {
					wantCalls = []policyCall{activeDeny, candidatePolicy, candidateDeny, activeAllow}
					if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "sandbox network policy not applied") {
						t.Errorf("rollback did not report the unacknowledged revoke: %d %s", response.Code, response.Body)
					}
				}
			}
			wantRollback := both
			if tc.failDenyReply {
				wantRollback = nil
			}
			if !slices.Equal(calls, wantCalls) || !slices.Equal(rollbackBuilds, wantRollback) {
				t.Errorf("unexpected policy or runtime rollback sequence: %+v; builds: %v", calls, rollbackBuilds)
			}
			if m.sandbox.Get() != beforeSandbox || !maps.Equal(m.global.Snapshot(), beforeGlobal) ||
				!maps.Equal(m.instances[first.ID].config.Snapshot(), beforeInstance) {
				t.Error("failed draft did not restore the active sandbox and both settings scopes")
			}
			if tc.failSync && tc.allowCandidate {
				failCandidate = false
				calls = nil
				if err := m.ApplyGlobalSettings(); err != nil || !slices.Equal(calls, []policyCall{candidateDeny}) {
					t.Errorf("later apply did not retry only the pending candidate revoke: %v; calls: %+v", err, calls)
				}
			}
		})
	}
}

func TestSQLGroupProbabilityDraftPersistenceIsolationAndHotApply(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	info, err := m.Create("Group Probability")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.Create("Other Instance")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	runtime := m.instances[info.ID].runtime
	body := `{"updates":[{"key":"ENABLE_PROACTIVE_REPLY","value":"true"},{"key":"PROACTIVE_REPLY_PROBABILITY","value":"0.5"},{"key":"PROACTIVE_REPLY_GROUP_PROBABILITIES","value":"{\"qq:synthetic-group\":0.25,\"telegram:synthetic-group\":0.38}"}]}`
	response := applySettingsDraft(m, info.ID, body)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
		t.Fatalf("save failed: %d %s", response.Code, response.Body.String())
	}
	if m.instances[info.ID].runtime != runtime || runtime.Scope.Context().Err() != nil {
		t.Fatal("group probability draft rebuilt or stopped the runtime")
	}
	for platform, want := range map[string]float64{"onebot": 0.25, "telegram": 0.38, "discord": 0.5} {
		if got := proactive.GetGroupProbability(runtime.Scope.Getenv, "synthetic-group", platform); got != want {
			t.Fatalf("%s probability=%v, want %v", platform, got, want)
		}
	}
	reopened, err := instanceconfig.OpenDatabase(m.db, info.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := proactive.GetGroupProbability(reopened.Get, "synthetic-group", "qq"); got != 0.25 {
		t.Fatalf("override did not persist: %v", got)
	}
	if m.instances[other.ID].config.Get(proactive.EnvGroupProbabilities) != "" || m.global.Get(proactive.EnvGroupProbabilities) != "" {
		t.Fatal("override leaked to another instance or global settings")
	}
	for _, malformed := range []string{"broken", "[]", "null"} {
		response = applySettingsDraft(m, info.ID, `{"updates":[{"key":"PROACTIVE_REPLY_GROUP_PROBABILITIES","value":"`+malformed+`"}]}`)
		if strings.Contains(response.Body.String(), `"success":true`) || proactive.GetGroupProbability(runtime.Scope.Getenv, "synthetic-group", "qq") != 0.25 {
			t.Fatalf("malformed draft replaced the valid override: %s", response.Body.String())
		}
	}
	response = applySettingsDraft(m, info.ID, `{"clearKeys":["PROACTIVE_REPLY_GROUP_PROBABILITIES"]}`)
	if !strings.Contains(response.Body.String(), `"success":true`) || proactive.GetGroupProbability(runtime.Scope.Getenv, "synthetic-group", "qq") != 0.5 {
		t.Fatalf("clear did not restore global probability: %s", response.Body.String())
	}
	if m.instances[info.ID].runtime != runtime {
		t.Fatal("clearing group probability rebuilt the runtime")
	}
}

func TestSQLSettingsDraftReenableProactiveUsesDefaultAfterClearingLegacyProbability(t *testing.T) {
	for _, probability := range []string{"0", "-0.1", "invalid", "NaN"} {
		t.Run(probability, func(t *testing.T) {
			m, err := NewDatabase(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			info, err := m.Create("Proactive Draft")
			if err != nil {
				t.Fatal(err)
			}
			config := m.instances[info.ID].config
			if err := config.Update("PROACTIVE_REPLY_PROBABILITY", probability, false); err != nil {
				t.Fatal(err)
			}
			if err := config.Update("ENABLE_PROACTIVE_REPLY", "false", false); err != nil {
				t.Fatal(err)
			}
			runtime := m.instances[info.ID].runtime
			if proactive.GetProbability(runtime.Scope.Getenv) != 0 {
				t.Fatal("disabled proactive replies must have zero probability")
			}
			response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"ENABLE_PROACTIVE_REPLY","value":"true"}],"clearKeys":["PROACTIVE_REPLY_PROBABILITY"]}`)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
				t.Fatalf("reenable failed: %s", response.Body.String())
			}
			if _, exists := config.Snapshot()["PROACTIVE_REPLY_PROBABILITY"]; exists {
				t.Fatal("legacy probability override was retained")
			}
			if got := proactive.GetProbability(runtime.Scope.Getenv); got != proactive.MinProbability {
				t.Fatalf("reenabling with the default must take effect: got %v", got)
			}
			if m.instances[info.ID].runtime != runtime {
				t.Fatal("proactive draft unnecessarily rebuilt the runtime")
			}
		})
	}
}

func TestSQLSettingsDraftAppliesOnceWithoutRebuildingHotRuntime(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	info, err := m.Create("Draft")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	runtime := m.instances[info.ID].runtime
	applyCount := 0
	m.SetGlobalApplyHook(func(applyRuntime func() error) error { applyCount++; return applyRuntime() })
	response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"BOT_NAME","value":"Draft Bot"},{"key":"BOT_ALIASES","value":"Draft,Fox"},{"key":"CONTROL_TOKEN","value":"synthetic-control-token"}],"clearKeys":["MAX_CONTEXT_MESSAGES"]}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
		t.Fatalf("save failed: %d %s", response.Code, response.Body.String())
	}
	if applyCount != 1 || m.instances[info.ID].runtime != runtime || runtime.Scope.Context().Err() != nil {
		t.Fatalf("draft applied incorrectly: applies=%d runtime changed=%v", applyCount, m.instances[info.ID].runtime != runtime)
	}
	if runtime.Scope.Getenv("BOT_NAME") != "Draft Bot" || runtime.Scope.Getenv("BOT_ALIASES") != "Draft,Fox" || m.global.Get("CONTROL_TOKEN") != "synthetic-control-token" {
		t.Fatal("batch did not apply both scopes")
	}
	if _, exists := m.instances[info.ID].config.Snapshot()["MAX_CONTEXT_MESSAGES"]; exists {
		t.Fatal("clear was not included in the same draft")
	}
}

func TestSQLSettingsDraftValidationAndWriteFailuresAreAtomic(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	info, err := m.Create("Draft")
	if err != nil {
		t.Fatal(err)
	}
	before := m.instances[info.ID].config.Get("BOT_NAME")
	for _, body := range []string{
		`{"updates":[{"key":"BOT_NAME","value":"bad"},{"key":"MAX_CONTEXT_MESSAGES","value":"1"}]}`,
		`{"updates":[{"key":"BOT_NAME","value":"bad"}],"clearKeys":["BOT_NAME"]}`,
		`{"updates":[{"key":"BOT_NAME","value":"bad"},{"key":"UPSTREAM_API_KEY","value":"retired"}]}`,
	} {
		response := applySettingsDraft(m, info.ID, body)
		if strings.Contains(response.Body.String(), `"success":true`) || m.instances[info.ID].config.Get("BOT_NAME") != before {
			t.Fatalf("invalid draft was partially written: %s", response.Body.String())
		}
	}
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_draft_token BEFORE INSERT ON settings
		WHEN NEW.key = 'CONTROL_TOKEN' BEGIN SELECT RAISE(ABORT, 'synthetic write failure'); END`); err != nil {
		t.Fatal(err)
	}
	response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"BOT_NAME","value":"bad"},{"key":"CONTROL_TOKEN","value":"synthetic-token"}]}`)
	if strings.Contains(response.Body.String(), `"success":true`) || m.instances[info.ID].config.Get("BOT_NAME") != before {
		t.Fatalf("write failure changed runtime cache: %s", response.Body.String())
	}
	reopened, err := instanceconfig.OpenDatabase(m.db, info.ID, false)
	if err != nil || reopened.Get("BOT_NAME") != before || m.global.Get("CONTROL_TOKEN") != "" {
		t.Fatalf("write failure persisted part of the draft: %v", err)
	}
}

func TestSQLSettingsDraftApplyFailureRestoresBothScopes(t *testing.T) {
	for _, reload := range []bool{false, true} {
		t.Run(map[bool]string{false: "hot", true: "constructor"}[reload], func(t *testing.T) {
			m, err := NewDatabase(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			info, err := m.Create("Draft")
			if err != nil {
				t.Fatal(err)
			}
			beforeName := m.instances[info.ID].config.Get("BOT_NAME")
			beforeIterations := m.instances[info.ID].config.Get("AGENT_MAX_ITERATIONS")
			applyCount := 0
			m.SetGlobalApplyHook(func(applyRuntime func() error) error {
				applyCount++
				if applyCount == 1 {
					return errors.New("synthetic listener failure")
				}
				return applyRuntime()
			})
			body := `{"updates":[{"key":"BOT_NAME","value":"changed"},{"key":"CONTROL_TOKEN","value":"synthetic-token"}]}`
			if reload {
				body = `{"updates":[{"key":"BOT_NAME","value":"changed"},{"key":"AGENT_MAX_ITERATIONS","value":"42"},{"key":"CONTROL_TOKEN","value":"synthetic-token"}]}`
			}
			response := applySettingsDraft(m, info.ID, body)
			if response.Code == http.StatusOK || m.global.Get("CONTROL_TOKEN") != "" || m.instances[info.ID].config.Get("BOT_NAME") != beforeName ||
				m.instances[info.ID].config.Get("AGENT_MAX_ITERATIONS") != beforeIterations || applyCount != 2 {
				t.Fatalf("apply failure did not restore both scopes: %d %s calls=%d", response.Code, response.Body.String(), applyCount)
			}
		})
	}
}

func TestSQLSettingsDraftRuntimeFailureRestoresGlobalScope(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	info, err := m.Create("Draft")
	if err != nil {
		t.Fatal(err)
	}
	before := m.instances[info.ID].config.Get("AGENT_MAX_ITERATIONS")
	builder := m.buildRuntime
	m.buildRuntime = func(manager *Manager, item *managed, config *instanceconfig.Store, enabled bool) (*Runtime, error) {
		if config.Get("AGENT_MAX_ITERATIONS") == "42" {
			return nil, errors.New("synthetic runtime failure")
		}
		return builder(manager, item, config, enabled)
	}
	response := applySettingsDraft(m, info.ID, `{"updates":[{"key":"AGENT_MAX_ITERATIONS","value":"42"},{"key":"CONTROL_TOKEN","value":"synthetic-token"}]}`)
	if response.Code == http.StatusOK || m.instances[info.ID].config.Get("AGENT_MAX_ITERATIONS") != before || m.global.Get("CONTROL_TOKEN") != "" {
		t.Fatalf("runtime failure left part of the draft: %d %s", response.Code, response.Body.String())
	}
}

func TestSQLSettingsDraftRollbackCannotOverwriteAnotherInstanceSave(t *testing.T) {
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a, err := m.Create("First")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Create("Second")
	if err != nil {
		t.Fatal(err)
	}
	applying := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	calls := 0
	m.SetGlobalApplyHook(func(applyRuntime func() error) error {
		calls++
		if calls == 1 {
			close(applying)
			<-release
			return errors.New("synthetic listener failure")
		}
		return applyRuntime()
	})
	first := make(chan *httptest.ResponseRecorder, 1)
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- applySettingsDraft(m, a.ID, `{"updates":[{"key":"CONTROL_TOKEN","value":"synthetic-first"}]}`)
	}()
	select {
	case <-applying:
	case <-time.After(10 * time.Second):
		t.Fatal("first draft did not reach global application")
	}
	if m.settingsWriteMu.TryLock() {
		m.settingsWriteMu.Unlock()
		t.Fatal("draft released the global write lock before application and rollback")
	}
	go func() {
		second <- applySettingsDraft(m, b.ID, `{"updates":[{"key":"CONTROL_TOKEN","value":"synthetic-second"}]}`)
	}()
	close(release)
	select {
	case response := <-first:
		if response.Code == http.StatusOK {
			t.Fatal("failed draft reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first draft did not finish rollback")
	}
	select {
	case response := <-second:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"success":true`) {
			t.Fatalf("second draft failed: %d %s", response.Code, response.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second draft remained blocked")
	}
	if calls != 3 || m.global.Get("CONTROL_TOKEN") != "synthetic-second" {
		t.Fatalf("rollback lost the successful draft: applies=%d", calls)
	}
}
