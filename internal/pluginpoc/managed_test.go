//go:build plugins

package pluginpoc

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestManagedCordis(t *testing.T) {
	for _, tc := range []struct {
		id, file, output string
		calls            int
	}{{plugins.Bundled, "bundled", "hello", 0}, {plugins.Local, "local", "hello", 0}, {plugins.Local, "local-upgrade", "hello #7", 1}} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile("../plugins/artifacts/" + tc.file + ".json")
			if err != nil {
				t.Fatal(err)
			}
			pkg, err := plugins.Verify(tc.id, string(raw))
			if err != nil {
				t.Fatal(err)
			}
			s := Scope{"instance", "actor", "session", 1}
			calls := 0
			cfg := Managed{Config: config(s), Allowed: func(live Scope) bool { return live == s }, Count: func(context.Context, Scope) (string, error) { calls++; return "7", nil }}
			var reg toolruntime.Registry
			if _, err := StartVerified(t.Context(), &reg, pkg, cfg); !errors.Is(err, ErrDenied) {
				t.Fatal("implicit grant", err)
			}
			cfg.GrantsForPackage = pkg.Permissions()
			r, err := StartVerified(t.Context(), &reg, pkg, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			other := s
			other.Session = "other"
			if _, snap := reg.Snapshot(scopeContext(t.Context(), other), nil); len(snap.Tools()) != 0 {
				t.Fatal("cross-session tool")
			}
			ctx, snap := reg.Snapshot(scopeContext(t.Context(), s), nil)
			inv, ok := snap.Bind(core.ToolCall{ID: "call", Function: core.ToolCallFunction{Name: "plugin__" + tc.id + "__echo", Arguments: `{"text":"hello"}`}})
			if !ok {
				t.Fatal("missing tool")
			}
			out, err := inv.Execute(ctx)
			if err != nil || out.Content != tc.output || calls != tc.calls {
				t.Fatal(out, err, calls)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			if _, snap := reg.Snapshot(ctx, nil); len(snap.Tools()) != 0 {
				t.Fatal("stale tool")
			}
		})
	}
}
