package instance

import (
	"archive/zip"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestRestoreModuleMemberRequiredSinceSchema22(t *testing.T) {
	m, _ := newBackupTestManager(t)
	source, err := m.Create("Synthetic module source")
	if err != nil {
		t.Fatal(err)
	}
	payload := storage.ModulePayload{
		ModuleID: "synthetic.module", RecordID: "synthetic-record", FormatVersion: 1,
		Data: []byte{0xff, 0x00, 0x41},
	}
	payload.SHA256 = storage.ModulePayloadDigest(payload.Data)
	if err := m.db.SaveModulePayload(context.Background(), source.ID, payload, nil); err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Manifest.DatabaseSchemaVersion != storage.SchemaVersion ||
		len(decoded.Modules) != 1 || !bytes.Equal(decoded.Modules[0].Data, payload.Data) {
		t.Fatalf("bad test fixture: schema %d with %d module records", decoded.Manifest.DatabaseSchemaVersion, len(decoded.Modules))
	}
	withoutModules := removeBackupModuleMember(t, archive)

	t.Run("schema 22", func(t *testing.T) {
		schema22 := rewriteBackupMember(t, withoutModules, "manifest.json", func(manifest map[string]any) {
			manifest["database_schema_version"] = storage.ModulePayloadSchemaVersion
			manifest["database_minimum_compatible_version"] = storage.ModulePayloadSchemaVersion
		})
		before, _ := m.List()
		_, err := m.RestoreInstanceZIP("Synthetic missing module member", schema22)
		if err == nil || !strings.Contains(err.Error(), `required ZIP member "modules.json" is missing`) {
			t.Fatalf("got %v, want missing module member error", err)
		}
		after, _ := m.List()
		if len(after) != len(before) {
			t.Fatalf("restore created an instance before rejecting the missing member: %d before, %d after", len(before), len(after))
		}
	})

	t.Run("schema 21", func(t *testing.T) {
		legacy := rewriteBackupMember(t, withoutModules, "manifest.json", func(manifest map[string]any) {
			manifest["database_schema_version"] = storage.ModulePayloadSchemaVersion - 1
			manifest["database_minimum_compatible_version"] = storage.ModulePayloadSchemaVersion - 1
		})
		if _, err := m.RestoreInstanceZIP("Synthetic legacy backup", legacy); err != nil {
			t.Fatalf("legacy restore without module member failed: %v", err)
		}
	})
}

func removeBackupModuleMember(t *testing.T, archive []byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	found := false
	for _, file := range reader.File {
		if file.Name == "modules.json" {
			found = true
			continue
		}
		if err := writer.Copy(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("export is missing modules.json before fixture rewrite")
	}
	return buffer.Bytes()
}
