package settings

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestConnectionSettingsValidateFinalDraftBeforeWriting(t *testing.T) {
	for _, adapter := range []string{"ONEBOT"} {
		t.Run(adapter, func(t *testing.T) {
			db, err := storage.Open(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			config, err := instanceconfig.OpenDatabase(db, "synthetic-connection-instance", false)
			if err != nil {
				t.Fatal(err)
			}
			svc := NewScoped(config, nil, nil)
			inbound := adapter + "_WS_INBOUND_TOKEN"
			for _, value := range []string{"synthetic secret", "synthetic\tsecret", "synthetic\r\nsecret"} {
				res, err := svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
					Updates: []*v1.EnvVar{{Key: inbound, Value: value}, {Key: "BOT_NAME", Value: "must-not-save"}},
				}))
				if err != nil || res.Msg.Success || strings.Contains(res.Msg.Error, "synthetic") || config.Get(inbound) != "" || config.Get("BOT_NAME") != "" {
					t.Fatal("invalid inbound credential was accepted, disclosed or partially saved")
				}
			}
			mode, url, token, enabled := adapter+"_WS_MODE", adapter+"_WS_URL", adapter+"_WS_TOKEN", adapter+"_WS_ENABLED"
			for _, value := range []string{"invalid", "forward"} {
				response, err := svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
					Updates: []*v1.EnvVar{{Key: "BOT_NAME", Value: "must-not-save"}, {Key: mode, Value: value}},
				}))
				if err != nil || response.Msg.Success || response.Msg.Error == "" {
					t.Fatalf("invalid draft accepted: %v %v", response, err)
				}
				if config.Get("BOT_NAME") != "" || config.Get(mode) != "" {
					t.Fatal("invalid draft partially persisted")
				}
			}
			response, err := svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
				Updates: []*v1.EnvVar{{Key: mode, Value: "forward"}, {Key: url, Value: "ws://127.0.0.1:1244/"}, {Key: token, Value: "synthetic-ws-token"}},
			}))
			if err != nil || !response.Msg.Success {
				t.Fatalf("complete draft rejected: %v %v", response, err)
			}
			reopened, err := instanceconfig.OpenDatabase(db, "synthetic-connection-instance", false)
			if err != nil || reopened.Get(mode) != "forward" || reopened.Get(token) != "synthetic-ws-token" {
				t.Fatalf("settings did not persist: %v", err)
			}
			for _, badURL := range []string{"http://example.invalid/", "ws://user:synthetic-url-secret@example.invalid/", "ws://example.invalid/#synthetic-url-secret"} {
				update, err := svc.UpdateEnvVar(context.Background(), connect.NewRequest(&v1.UpdateEnvVarRequest{Key: url, Value: badURL}))
				if err != nil || update.Msg.Success || strings.Contains(update.Msg.Error, "synthetic-url-secret") {
					t.Fatalf("invalid URL accepted or leaked: %v %v", update, err)
				}
				if config.Get(url) != "ws://127.0.0.1:1244/" {
					t.Fatal("invalid URL replaced saved settings")
				}
			}
			deleted, err := svc.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{Key: url}))
			if err != nil || deleted.Msg.Success || config.Get(url) == "" {
				t.Fatalf("removed URL of active forward configuration: %v %v", deleted, err)
			}
			response, err = svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
				Updates: []*v1.EnvVar{{Key: mode, Value: "reverse"}}, ClearKeys: []string{url, token},
			}))
			if err != nil || !response.Msg.Success || config.Get(mode) != "reverse" || config.Get(url) != "" || config.Get(token) != "" {
				t.Fatalf("reverse transition rejected: %v %v", response, err)
			}
			deleted, err = svc.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{Key: mode}))
			if err != nil || !deleted.Msg.Success || config.Get(mode) != "" {
				t.Fatalf("reset to default reverse failed: %v %v", deleted, err)
			}
			response, err = svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
				Updates: []*v1.EnvVar{{Key: enabled, Value: "false"}, {Key: mode, Value: "forward"}},
			}))
			if err != nil || !response.Msg.Success {
				t.Fatalf("disabled forward configuration rejected: %v %v", response, err)
			}
			for _, value := range []string{"true", "invalid"} {
				update, err := svc.UpdateEnvVar(context.Background(), connect.NewRequest(&v1.UpdateEnvVarRequest{Key: enabled, Value: value}))
				if err != nil || update.Msg.Success || config.Get(enabled) != "false" {
					t.Fatalf("invalid enable replaced the disabled flag: %v %v", update, err)
				}
			}
			deleted, err = svc.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{Key: enabled}))
			if err != nil || deleted.Msg.Success || config.Get(enabled) != "false" {
				t.Fatal("clearing the flag enabled an incomplete forward configuration")
			}
			response, err = svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
				Updates: []*v1.EnvVar{{Key: enabled, Value: "true"}, {Key: url, Value: "ws://127.0.0.1:1244/"}},
			}))
			if err != nil || !response.Msg.Success || config.Get(enabled) != "true" {
				t.Fatalf("valid atomic re-enable failed: %v %v", response, err)
			}
		})
	}
}

func TestSandboxValidationReturnsLocalizedSettingsErrors(t *testing.T) {
	t.Setenv("FA_SANDBOX_AUTH_TOKEN", "")
	const secret = "synthetic-sandbox-secret"
	namespaceHint := []string{"「允许沙箱联网」", "「沙箱会话命名空间」", "frostagent", "my-frostagent"}
	for _, tc := range []struct {
		name     string
		scope    string
		initial  map[string]string
		key      string
		value    string
		wantText []string
	}{
		{
			name: "network switch with default namespace", key: "SANDBOX_ALLOW_NETWORK", value: "true",
			wantText: namespaceHint,
		},
		{
			name: "enable sandbox with shared network owner", scope: "global",
			initial: map[string]string{"SANDBOX_ALLOW_NETWORK": "true", "SANDBOX_AUTH_TOKEN": secret},
			key:     "SANDBOX_ENABLED", value: "true", wantText: namespaceHint,
		},
		{
			name: "invalid gateway address", scope: "global",
			initial: map[string]string{"SANDBOX_ENABLED": "true", "SANDBOX_AUTH_TOKEN": secret},
			key:     "SANDBOX_BASE_URL", value: "ftp://user:" + secret + "@gateway.invalid",
			wantText: []string{"「沙箱网关地址」", "HTTP 或 HTTPS"},
		},
		{
			name: "enable sandbox without token", scope: "global", key: "SANDBOX_ENABLED", value: "true",
			wantText: []string{"「启用隔离命令执行」", "请填写「沙箱网关 Token」"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := instanceconfig.Open(filepath.Join(t.TempDir(), "global.env"), true)
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range tc.initial {
				if err := store.Update(key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			before := store.Snapshot()
			svc := NewScoped(nil, store, nil)
			response, err := svc.UpdateEnvVars(context.Background(), connect.NewRequest(&v1.UpdateEnvVarsRequest{
				Scope: tc.scope, Updates: []*v1.EnvVar{{Key: tc.key, Value: tc.value}},
			}))
			if err != nil {
				t.Fatal(err)
			}
			msg := response.Msg
			if msg.Success || msg.State != "failed" || response.Header().Get(WriteStateHeader) != "failed" {
				t.Fatalf("expected failed validation, got %v", msg)
			}
			for _, text := range tc.wantText {
				if !strings.Contains(msg.Error, text) {
					t.Errorf("error %q is missing %q", msg.Error, text)
				}
			}
			if strings.Contains(msg.Error, "SANDBOX_") || strings.Contains(msg.Error, secret) {
				t.Errorf("error exposes raw configuration details: %q", msg.Error)
			}
			if len(msg.Errors) != 1 || msg.Errors[0].Message != msg.Error {
				t.Errorf("validation details should carry the localized error: %v", msg.Errors)
			}
			if !maps.Equal(store.Snapshot(), before) {
				t.Error("validation failure changed the saved settings")
			}
		})
	}
}

func TestConnectionSettingMetadataAndIsolation(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	config, err := instanceconfig.OpenDatabase(db, "synthetic-connection-instance", false)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewScoped(config, nil, nil)
	listed, err := svc.ListEnvVars(context.Background(), connect.NewRequest(&v1.ListEnvVarsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	entries := make(map[string]*v1.EnvVar)
	for _, entry := range listed.Msg.EnvVars {
		entries[entry.Key] = entry
	}
	for _, adapter := range []string{"ONEBOT"} {
		for _, suffix := range []string{"_WS_ENABLED", "_WS_MODE", "_WS_URL", "_WS_TOKEN", "_WS_INBOUND_TOKEN"} {
			key := adapter + suffix
			entry := entries[key]
			secret := suffix == "_WS_TOKEN" || suffix == "_WS_INBOUND_TOKEN"
			if entry == nil || entry.IsSecret != secret || instanceconfig.GlobalKeys[key] {
				t.Fatalf("incorrect connection metadata for %s", key)
			}
			if suffix == "_WS_MODE" && entry.ResetHint != "reverse" {
				t.Fatal("default must preserve reverse mode")
			}
			if suffix == "_WS_ENABLED" && entry.ResetHint != "true" {
				t.Fatal("existing connections must remain enabled by default")
			}
			if !instanceconfig.InstanceRestartKeys[key] {
				t.Fatalf("legacy lifecycle missing connection key %s", key)
			}
			if secret && ExportableValueKeys()[key] {
				t.Fatal("connection credential included in non-secret settings export")
			}
		}
	}
}
