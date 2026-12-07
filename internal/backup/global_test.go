package backup

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestImportLegacyGlobalControlToken(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	global, err := instanceconfig.OpenDatabase(db, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := global.Update("CONTROL_TOKEN", "synthetic-destination-token", false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, values, want string }{
		{"redacted legacy", `"MCP_CONTROL_TOKEN":""`, ""},
		{"redacted admin", `"ADMIN_TOKEN":""`, ""},
		{"redacted legacy keys", `"ADMIN_TOKEN":"", "MCP_CONTROL_TOKEN":""`, ""},
		{"admin secret", `"ADMIN_TOKEN":"synthetic-old"`, "global setting CONTROL_TOKEN is not importable"},
		{"differing admin and current secrets", `"ADMIN_TOKEN":"synthetic-old", "CONTROL_TOKEN":"synthetic-new"`, "ADMIN_TOKEN and CONTROL_TOKEN have conflicting values"},
		{"redacted pair", `"MCP_CONTROL_TOKEN":"", "CONTROL_TOKEN":""`, ""},
		{"differing secrets", `"MCP_CONTROL_TOKEN":"synthetic-old", "CONTROL_TOKEN":"synthetic-new"`, "MCP_CONTROL_TOKEN and CONTROL_TOKEN have conflicting values"},
		{"legacy secret", `"MCP_CONTROL_TOKEN":"synthetic-old"`, "global setting CONTROL_TOKEN is not importable"},
		{"legacy secret with redacted current", `"MCP_CONTROL_TOKEN":"synthetic-old", "CONTROL_TOKEN":""`, "global setting CONTROL_TOKEN is not importable"},
		{"current secret with redacted legacy", `"MCP_CONTROL_TOKEN":"", "CONTROL_TOKEN":"synthetic-new"`, "global setting CONTROL_TOKEN is not importable"},
		{"matching secrets", `"MCP_CONTROL_TOKEN":"synthetic-old", "CONTROL_TOKEN":"synthetic-old"`, "global setting CONTROL_TOKEN is not importable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := global.Update("LISTEN_ADDR", "127.0.0.1:11024", false); err != nil {
				t.Fatal(err)
			}
			var data GlobalSettings
			if err := json.Unmarshal([]byte(`{"format_version":1,"settings":{"LISTEN_ADDR":"127.0.0.1:11025",`+tc.values+`}}`), &data); err != nil {
				t.Fatal(err)
			}
			input := maps.Clone(data.Values)
			err := ImportGlobalSettings(global, data)
			if tc.want == "" {
				if err != nil || global.Get("LISTEN_ADDR") != "127.0.0.1:11025" {
					t.Fatalf("legacy backup import failed: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || global.Get("LISTEN_ADDR") != "127.0.0.1:11024" || strings.Contains(err.Error(), "synthetic-") {
				t.Fatalf("invalid import changed settings or returned the wrong error: %v", err)
			}
			if global.Get("CONTROL_TOKEN") != "synthetic-destination-token" {
				t.Fatal("import changed the destination secret")
			}
			if !maps.Equal(data.Values, input) {
				t.Fatal("import mutated its input")
			}
		})
	}
}
