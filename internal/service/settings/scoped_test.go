package settings

import (
	"connectrpc.com/connect"
	"context"
	"errors"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedSettingsRetainTrustBoundaryWithoutProcessEnv(t *testing.T) {
	t.Setenv("BOT_NAME", "process-sentinel")
	t.Setenv("SYSTEM_PROMPT", "shared-process-sentinel")
	dir := t.TempDir()
	c, err := instanceconfig.Open(filepath.Join(dir, "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	g, err := instanceconfig.Open(filepath.Join(dir, "global.env"), true)
	if err != nil {
		t.Fatal(err)
	}
	sandboxManager := sandbox.NewConfigManager(sandbox.Config{BaseURL: "http://gateway.invalid", AuthToken: "synthetic-token"})
	svc := NewScoped(c, g, sandboxManager)
	if err = c.Replace("# keep-comment\nexport BOT_NAME = 'old'\nBOT_ALIASES=\"alias\" BOT_NAME=\"duplicate\"\n"); err != nil {
		t.Fatal(err)
	}
	update := func(key, value string) bool {
		t.Helper()
		res, err := svc.UpdateEnvVar(context.Background(), connect.NewRequest(&v1.UpdateEnvVarRequest{Key: key, Value: value}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Success
	}
	if !update(" BOT_NAME ", "new") {
		t.Fatal("valid update rejected")
	}
	raw, _ := c.Raw()
	if !strings.Contains(raw, "# keep-comment") || c.Get("BOT_ALIASES") != "alias" || strings.Count(raw, "BOT_NAME=") != 1 {
		t.Fatal("structured mutation damaged siblings")
	}
	for _, test := range []struct{ key, value string }{
		{"ARBITRARY_UNSAFE_CMD", "bad"},
		{"BOT_NAME", "bad\nINJECTED=yes"},
		{"BOT_NAME", "bad\x00value"},
		{"BRAIN_PATH", "external.json"},
	} {
		if update(test.key, test.value) {
			t.Fatalf("unsafe update accepted: %s", test.key)
		}
	}
	if !update("SYSTEM_PROMPT", "line1\nline2") || c.Get("SYSTEM_PROMPT") != "line1\nline2" || g.Get("SYSTEM_PROMPT") != "" {
		t.Fatal("instance prompt scope or roundtrip broken")
	}
	instanceRaw, err := c.Raw()
	if err != nil || !strings.Contains(instanceRaw, "line1\\nline2") {
		t.Fatalf("instance prompt file was not updated: raw=%q error=%v", instanceRaw, err)
	}
	if !update("SANDBOX_ENABLED", "true") || !sandboxManager.Get().Enabled || g.Get("SANDBOX_ENABLED") != "true" {
		t.Fatal("shared sandbox enable did not apply immediately")
	}
	deleteResponse, err := svc.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{Key: "SANDBOX_ENABLED"}))
	if err != nil || !deleteResponse.Msg.Success || sandboxManager.Get().Enabled {
		t.Fatalf("shared sandbox disable failed: response=%v error=%v", deleteResponse, err)
	}
	if update("SANDBOX_ALLOW_NETWORK", "true") {
		t.Fatal("network access must be rejected while the namespace is the shared default")
	}
	if !update("SANDBOX_SESSION_NAMESPACE", "unique-installation") {
		t.Fatal("namespace update rejected")
	}
	if !update("SANDBOX_ALLOW_NETWORK", "true") || !sandboxManager.Get().AllowNetwork || g.Get("SANDBOX_ALLOW_NETWORK") != "true" {
		t.Fatal("sandbox network switch did not apply immediately")
	}
	if sandboxManager.Get().Enabled {
		t.Fatal("sandbox network switch must not enable the sandbox")
	}
	var revoked int
	var revokeErr error
	sandboxManager.SetNetworkPolicyApplier(func(_ context.Context, _ sandbox.Config, allow bool) error {
		if !allow {
			revoked++
		}
		return revokeErr
	})
	deleteResponse, err = svc.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{Key: "SANDBOX_ALLOW_NETWORK"}))
	if err != nil || !deleteResponse.Msg.Success || sandboxManager.Get().AllowNetwork || revoked != 1 {
		t.Fatalf("sandbox network revoke failed: response=%v error=%v revoked=%d", deleteResponse, err, revoked)
	}
	if !update("SANDBOX_ALLOW_NETWORK", "true") || revoked != 1 {
		t.Fatal("enabling network access must not revoke anything")
	}
	revokeErr = errors.New("gateway unavailable")
	if update("SANDBOX_ALLOW_NETWORK", "false") {
		t.Fatal("a failed revocation must not be reported as success")
	}
	if sandboxManager.Get().AllowNetwork || g.Get("SANDBOX_ALLOW_NETWORK") != "false" {
		t.Fatal("new commands must be isolated even when revoking existing sessions failed")
	}
	if !update("ACTIONSCAT_MANAGEMENT_TOKEN", `C:\synthetic\`) || c.Get("ACTIONSCAT_MANAGEMENT_TOKEN") != `C:\synthetic\` {
		t.Fatal("trailing backslash did not roundtrip")
	}
	if os.Getenv("BOT_NAME") != "process-sentinel" || os.Getenv("SYSTEM_PROMPT") != "shared-process-sentinel" {
		t.Fatal("scoped mutation changed process environment")
	}
}

func TestScopedSettingsSharedKeys(t *testing.T) {
	dir := t.TempDir()
	c, err := instanceconfig.Open(filepath.Join(dir, "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	g, err := instanceconfig.Open(filepath.Join(dir, "global.env"), true)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Global-only settings service updates global store
	svcGlobal := NewScoped(nil, g, nil)
	resp, err := svcGlobal.UpdateEnvVar(context.Background(), connect.NewRequest(&v1.UpdateEnvVarRequest{
		Key:   "SECURITY_GATEWAY_TIMEOUT",
		Value: "50s",
	}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("failed to update SECURITY_GATEWAY_TIMEOUT on global service: %v", err)
	}
	if g.Get("SECURITY_GATEWAY_TIMEOUT") != "50s" {
		t.Fatalf("expected global store to have 50s, got %q", g.Get("SECURITY_GATEWAY_TIMEOUT"))
	}

	// 2. Instance settings service reads inherited global value when instance value is unset
	svcInstance := NewScoped(c, g, nil)
	listResp, err := svcInstance.ListEnvVars(context.Background(), connect.NewRequest(&v1.ListEnvVarsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	foundTimeout := false
	for _, ev := range listResp.Msg.EnvVars {
		if ev.Key == "SECURITY_GATEWAY_TIMEOUT" {
			foundTimeout = true
			if ev.Value != "50s" || !ev.IsInherited || !strings.Contains(ev.ResetHint, "50s") {
				t.Fatalf("expected inherited global value 50s, got %q", ev.Value)
			}
		}
	}
	if !foundTimeout {
		t.Fatal("SECURITY_GATEWAY_TIMEOUT not found in ListEnvVars")
	}

	// 3. Updating on instance settings service overrides instance store without mutating global
	resp, err = svcInstance.UpdateEnvVar(context.Background(), connect.NewRequest(&v1.UpdateEnvVarRequest{
		Key:   "SECURITY_GATEWAY_TIMEOUT",
		Value: "35s",
	}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("failed to update SECURITY_GATEWAY_TIMEOUT on instance service: %v", err)
	}
	if c.Get("SECURITY_GATEWAY_TIMEOUT") != "35s" {
		t.Fatalf("expected instance store to have 35s, got %q", c.Get("SECURITY_GATEWAY_TIMEOUT"))
	}
	if g.Get("SECURITY_GATEWAY_TIMEOUT") != "50s" {
		t.Fatalf("global store must remain 50s, got %q", g.Get("SECURITY_GATEWAY_TIMEOUT"))
	}

	// 4. ListEnvVars on instance now returns instance override
	listResp, err = svcInstance.ListEnvVars(context.Background(), connect.NewRequest(&v1.ListEnvVarsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range listResp.Msg.EnvVars {
		if ev.Key == "SECURITY_GATEWAY_TIMEOUT" {
			if ev.Value != "35s" || ev.IsInherited {
				t.Fatalf("expected instance override value 35s, got %q", ev.Value)
			}
		}
	}

	// 5. Deleting on instance restores inheritance of global value
	delResp, err := svcInstance.DeleteEnvVar(context.Background(), connect.NewRequest(&v1.DeleteEnvVarRequest{
		Key: "SECURITY_GATEWAY_TIMEOUT",
	}))
	if err != nil || !delResp.Msg.Success {
		t.Fatalf("failed to delete on instance service: %v", err)
	}
	if c.Get("SECURITY_GATEWAY_TIMEOUT") != "" {
		t.Fatalf("expected instance store to be cleared, got %q", c.Get("SECURITY_GATEWAY_TIMEOUT"))
	}
	if g.Get("SECURITY_GATEWAY_TIMEOUT") != "50s" {
		t.Fatalf("global store must remain 50s after instance delete, got %q", g.Get("SECURITY_GATEWAY_TIMEOUT"))
	}
	listResp, err = svcInstance.ListEnvVars(context.Background(), connect.NewRequest(&v1.ListEnvVarsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range listResp.Msg.EnvVars {
		if value.Key == "SECURITY_GATEWAY_TIMEOUT" && (value.Value != "50s" || !value.IsInherited || !strings.Contains(value.ResetHint, "50s")) {
			t.Fatalf("cleared override must return to the inherited placeholder: %#v", value)
		}
	}
}
