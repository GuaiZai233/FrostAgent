package migrations_test

import (
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestEmbeddedGlobalSettingRenamesMatchCatalog(t *testing.T) {
	aliases, err := storage.LegacySettingAliases("global")
	if err != nil {
		t.Fatal(err)
	}
	if storage.SchemaVersion < 23 || aliases["MCP_CONTROL_TOKEN"] != "CONTROL_TOKEN" || aliases["ADMIN_TOKEN"] != "CONTROL_TOKEN" {
		t.Fatalf("schema version %d with aliases %v lacks the v23 token aliases", storage.SchemaVersion, aliases)
	}
	for old, current := range aliases {
		if instanceconfig.GlobalKeys[old] || !instanceconfig.GlobalKeys[current] {
			t.Errorf("catalog does not retire %s and recognize %s", old, current)
		}
	}
}
