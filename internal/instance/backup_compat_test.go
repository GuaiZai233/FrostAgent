package instance

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// rewriteBackupMember returns archive with one JSON member edited in place.
func rewriteBackupMember(t *testing.T, archive []byte, member string, edit func(map[string]any)) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	found := false
	for _, f := range reader.File {
		source, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(source)
		source.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == member {
			found = true
			var value map[string]any
			if err := json.Unmarshal(content, &value); err != nil {
				t.Fatal(err)
			}
			edit(value)
			if content, err = json.Marshal(value); err != nil {
				t.Fatal(err)
			}
		}
		target, err := writer.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatalf("backup has no %s member", member)
	}
	return buffer.Bytes()
}

func newBackupTestManager(t *testing.T) (*Manager, []byte) {
	t.Helper()
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	m, err := NewDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	source, err := m.Create("Synthetic compat source")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	return m, archive
}

func TestVerifyRejectsMCPURLThatRestoreRejects(t *testing.T) {
	m, archive := newBackupTestManager(t)
	broken := rewriteBackupMember(t, archive, "setting.json", func(settings map[string]any) {
		cfg, _ := settings["mcp"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
			settings["mcp"] = cfg
		}
		servers, _ := cfg["servers"].([]any)
		cfg["servers"] = append(servers, map[string]any{"id": "review", "name": "review", "enabled": false,
			"transport": map[string]any{"type": "sse", "url": "https://"}})
	})
	_, verifyErr := m.VerifyBackup(context.Background(), broken, "Synthetic compat restore")
	before, _ := m.List()
	_, restoreErr := m.RestoreInstanceZIP("Synthetic compat restore", broken)
	after, _ := m.List()
	if restoreErr == nil {
		t.Fatal("restore accepted an MCP server without a usable HTTP URL")
	}
	if verifyErr == nil {
		t.Fatalf("verification accepted a backup that restore rejects: %v", restoreErr)
	}
	if !strings.Contains(verifyErr.Error(), "review") || len(before) != len(after) {
		t.Fatalf("verify error=%v, instances before=%d after=%d", verifyErr, len(before), len(after))
	}
}

func TestRestoreCompatibilityUsesMinimumVersion(t *testing.T) {
	m, archive := newBackupTestManager(t)
	newer := rewriteBackupMember(t, archive, "manifest.json", func(manifest map[string]any) {
		manifest["database_schema_version"] = storage.SupportedSchemaVersion + 1
		manifest["database_minimum_compatible_version"] = storage.SupportedSchemaVersion
	})
	if plan, err := m.VerifyBackup(context.Background(), newer, "Synthetic newer source"); err != nil || plan["valid"] != true {
		t.Fatalf("newer source with compatible content rejected: %v %v", plan, err)
	}
	restored, err := m.RestoreInstanceZIP("Synthetic newer source", newer)
	if err != nil {
		t.Fatal("restore rejected a compatible newer-source backup:", err)
	}
	if restored.Enabled {
		t.Fatal("restored instance must start disabled")
	}

	requiresNewer := rewriteBackupMember(t, archive, "manifest.json", func(manifest map[string]any) {
		manifest["database_schema_version"] = storage.SupportedSchemaVersion + 1
		manifest["database_minimum_compatible_version"] = storage.SupportedSchemaVersion + 1
	})
	if _, err := m.VerifyBackup(context.Background(), requiresNewer, "Synthetic future"); err == nil {
		t.Fatal("verification accepted a backup that needs newer database capabilities")
	}
	if _, err := m.RestoreInstanceZIP("Synthetic future", requiresNewer); err == nil {
		t.Fatal("restore accepted a backup that needs newer database capabilities")
	}
}

func TestRestoreRefusesFieldsItCannotPreserve(t *testing.T) {
	m, archive := newBackupTestManager(t)
	now := time.Now().UTC()
	entry, err := json.Marshal(memory.MemoryEntry{ID: "synthetic-memory", Owner: "synthetic-user",
		Content: "synthetic fact", Source: memory.Source("manual"), CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	withMemory := func(extra map[string]any) []byte {
		return rewriteBackupMember(t, archive, "memory.json", func(memories map[string]any) {
			var record map[string]any
			if err := json.Unmarshal(entry, &record); err != nil {
				t.Fatal(err)
			}
			for key, value := range extra {
				record[key] = value
			}
			memories["private_entries"] = []any{record}
		})
	}
	newerManifest := func(zip []byte) []byte {
		return rewriteBackupMember(t, zip, "manifest.json", func(manifest map[string]any) {
			manifest["database_schema_version"] = storage.SupportedSchemaVersion + 1
			manifest["database_minimum_compatible_version"] = storage.SupportedSchemaVersion
		})
	}

	// Known content from a newer source still restores and re-exports intact.
	known := newerManifest(withMemory(nil))
	restored, err := m.RestoreInstanceZIP("Synthetic known fields", known)
	if err != nil {
		t.Fatal("known-only memory backup rejected:", err)
	}
	exported, err := m.InstanceZIP(restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := backup.DecodeInstanceZIP(exported)
	if err != nil || len(decoded.Memories.PrivateEntries) != 1 || decoded.Memories.PrivateEntries[0].Content != "synthetic fact" {
		t.Fatalf("known memory lost in round trip: %+v %v", decoded.Memories.PrivateEntries, err)
	}

	// A second JSON value after a memory record with a retired field must not
	// slip past the trailing-content check when the retired field is removed.
	retired := withMemory(map[string]any{"visibility": "public"})
	if _, err := m.RestoreInstanceZIP("Synthetic retired field", retired); err != nil {
		t.Fatal("retired visibility label rejected:", err)
	}
	trailing := appendToBackupMember(t, retired, "memory.json", `{"format_version":1}`)
	before, _ := m.List()
	_, verifyErr := m.VerifyBackup(context.Background(), trailing, "Synthetic trailing content")
	_, restoreErr := m.RestoreInstanceZIP("Synthetic trailing content", trailing)
	after, _ := m.List()
	for label, err := range map[string]error{"verify": verifyErr, "restore": restoreErr} {
		if err == nil || !strings.Contains(err.Error(), "memory.json contains trailing content") {
			t.Fatalf("%s accepted trailing content after a retired field: %v", label, err)
		}
	}
	if len(before) != len(after) {
		t.Fatal("rejected trailing-content restore created an instance")
	}

	cases := map[string][]byte{
		"memory record field": newerManifest(withMemory(map[string]any{"source_excerpt_language": "zh-CN"})),
		"top-level member field": rewriteBackupMember(t, archive, "setting.json", func(settings map[string]any) {
			settings["synthetic_future_module"] = map[string]any{"enabled": true}
		}),
	}
	for name, broken := range cases {
		t.Run(name, func(t *testing.T) {
			field := `"source_excerpt_language"`
			member := "memory.json"
			if name == "top-level member field" {
				field, member = `"synthetic_future_module"`, "setting.json"
			}
			before, _ := m.List()
			_, verifyErr := m.VerifyBackup(context.Background(), broken, "Synthetic lossy restore")
			_, restoreErr := m.RestoreInstanceZIP("Synthetic lossy restore", broken)
			after, _ := m.List()
			for label, err := range map[string]error{"verify": verifyErr, "restore": restoreErr} {
				if err == nil || !strings.Contains(err.Error(), member) || !strings.Contains(err.Error(), field) {
					t.Fatalf("%s must name %s and %s, got %v", label, member, field, err)
				}
			}
			if len(before) != len(after) {
				t.Fatal("rejected restore created an instance")
			}
		})
	}
}

// appendToBackupMember returns archive with suffix appended to one member's raw bytes.
func appendToBackupMember(t *testing.T, archive []byte, member, suffix string) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, f := range reader.File {
		source, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(source)
		source.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == member {
			content = append(content, suffix...)
		}
		target, err := writer.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}
