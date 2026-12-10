package instance

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/settingscontract"
)

func TestSettingsLifecycleSQLClassification(t *testing.T) {
	entries := loadSettingsLifecycle(t)
	for key, entry := range entries {
		t.Run(key, func(t *testing.T) {
			hot := hotInstanceSettings
			if entry.Scope == "global" {
				hot = hotGlobalSettings
			}
			if hot[key] != entry.SQLHot {
				t.Errorf("%s: SQL hot table=%v, inventory=%v (%s)", key, hot[key], entry.SQLHot, entry.Scope)
			}
			if entry.Catalog != "absent" && (entry.Catalog == "restart") != !entry.SQLHot {
				t.Errorf("%s: catalog=%s must describe SQL instance rebuild=%v", key, entry.Catalog, !entry.SQLHot)
			}
			if entry.Scope != "global" && entry.InstanceRestart != !entry.SQLHot {
				t.Errorf("%s: instance restart metadata must describe SQL instance rebuild=%v", key, !entry.SQLHot)
			}
			if entry.Scope != "global" && entry.SQLHot && entry.ControlRestart {
				t.Errorf("%s: hot instance setting conflicts with Control Plane restart metadata", key)
			}
			// Exercise insert, replacement and deletion, keeping an unrelated key
			// unchanged. Shared keys can be saved through either SQL scope.
			for _, change := range []struct {
				name          string
				before, after map[string]string
			}{
				{"insert", map[string]string{"SYNTHETIC_UNCHANGED_SETTING": "sentinel"}, map[string]string{"SYNTHETIC_UNCHANGED_SETTING": "sentinel", key: "first"}},
				{"replace", map[string]string{key: "first"}, map[string]string{key: "second"}},
				{"delete", map[string]string{key: "first"}, map[string]string{}},
				{"insert empty", map[string]string{}, map[string]string{key: ""}},
				{"replace with empty", map[string]string{key: "first"}, map[string]string{key: ""}},
				{"delete empty", map[string]string{key: ""}, map[string]string{}},
			} {
				if entry.Scope != "instance" {
					if got := needsGlobalRuntimeReload(change.before, change.after); got != !entry.SQLHot {
						t.Errorf("%s/%s: global reload=%v, want %v", key, change.name, got, !entry.SQLHot)
					}
				}
				if entry.Scope != "global" {
					if got := onlyHotInstanceChanges(change.before, change.after); got != entry.SQLHot {
						t.Errorf("%s/%s: onlyHotInstanceChanges=%v, want %v", key, change.name, got, entry.SQLHot)
					}
				}
			}
		})
	}
	for name, keys := range map[string]map[string]bool{"instance": hotInstanceSettings, "global": hotGlobalSettings} {
		for key := range keys {
			entry, exists := entries[key]
			if !exists || (name == "global") != (entry.Scope == "global") {
				t.Errorf("%s: %s hot table has no matching scope inventory", key, name)
			}
		}
	}
	if onlyHotInstanceChanges(nil, nil) || needsGlobalRuntimeReload(nil, nil) {
		t.Error("no-op settings change must not request an apply")
	}
	for _, key := range []string{"AGENT_MAX_ITERATIONS", "GROUP_COMPACT_BUFFER_SIZE", "MEMORY_REFLECTION_TIMEOUT", "SYNTHETIC_UNKNOWN_SETTING"} {
		if onlyHotInstanceChanges(nil, map[string]string{"BOT_NAME": "new", key: "new"}) {
			t.Errorf("%s: mixed draft incorrectly classified as hot", key)
		}
	}
	if !needsGlobalRuntimeReload(nil, map[string]string{"SYNTHETIC_UNKNOWN_SETTING": "new"}) {
		t.Error("unknown global keys must retain conservative reload behavior")
	}
}

// Keep executable test helpers in _test.go so ordinary package coverage measures
// the production paths exercised by these tests.
func loadSettingsLifecycle(t *testing.T) map[string]settingscontract.Entry {
	t.Helper()
	var rows []settingscontract.Entry
	decoder := json.NewDecoder(bytes.NewReader(settingscontract.Inventory))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("empty lifecycle inventory")
	}
	entries := make(map[string]settingscontract.Entry, len(rows))
	for _, row := range rows {
		if _, exists := entries[row.Key]; row.Key == "" || exists {
			t.Fatalf("empty or duplicate lifecycle key %q", row.Key)
		}
		entries[row.Key] = row
	}
	return entries
}
