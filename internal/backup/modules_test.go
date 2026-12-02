package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestOpaqueModuleBackupRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"synthetic-source", "synthetic-target"} {
		if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: id, Name: id, CreatedAt: time.Now()}, 2); err != nil {
			t.Fatal(err)
		}
	}
	p := storage.ModulePayload{ModuleID: "future.plugin", RecordID: "opaque", FormatVersion: 37, Data: []byte{255, 0, 1, '{', '}', 128}}
	p.SHA256 = storage.ModulePayloadDigest(p.Data)
	if err := db.SaveModulePayload(ctx, "synthetic-source", p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(db.Bind(`UPDATE schema_meta SET version=?,min_compatible_version=22`), storage.SchemaVersion+5); err != nil {
		t.Fatal(err)
	}
	archive, err := BuildInstanceZIP(db, "synthetic-source", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Modules) != 1 || !bytes.Equal(decoded.Modules[0].Data, p.Data) {
		t.Fatal("unknown bytes changed")
	}
	if err := db.RestoreModulePayloads(ctx, "synthetic-target", decoded.Modules); err != nil {
		t.Fatal(err)
	}
	archive, err = BuildInstanceZIP(db, "synthetic-target", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Modules) != 1 || !bytes.Equal(decoded.Modules[0].Data, p.Data) || !decoded.Modules[0].RequiresRebind {
		t.Fatal("restore/re-export changed payload or enabled execution")
	}
	for name, records := range map[string][]storage.ModulePayload{"duplicate": {p, p}, "checksum": {p}} {
		t.Run(name, func(t *testing.T) {
			if name == "checksum" {
				records[0].SHA256 = "bad"
			}
			bad, err := json.Marshal(ModulePayloads{ProtocolVersion: 1, Records: records})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeInstanceZIP(replaceModuleMember(t, archive, bad)); err == nil {
				t.Fatal("invalid module archive accepted")
			}
		})
	}
}

func TestModuleZIPStrictJSON(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := "synthetic-module-json"
	if err := db.CreateInstance(context.Background(), storage.InstanceRecord{ID: id, Name: id, CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	archive, err := BuildInstanceZIP(db, id, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	validPayload, err := json.Marshal(storage.ModulePayload{
		ModuleID: "synthetic.module", RecordID: "synthetic-record", FormatVersion: 1,
		SHA256: storage.ModulePayloadDigest(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	record := string(validPayload)
	withRecords := func(records string) string { return `{"protocol_version":1,"records":` + records + `}` }
	for _, tc := range []struct {
		name, member, wantError string
	}{
		{"duplicate protocol", `{"protocol_version":2,"protocol_version":1,"records":[]}`, `duplicate field "protocol_version"`},
		{"invalid record before duplicate array", `{"protocol_version":1,"records":[null],"records":[]}`, `module payload record`},
		{"duplicate records both valid", `{"protocol_version":1,"records":[],"records":[]}`, `duplicate field "records"`},
		{"escaped duplicate", `{"protocol_version":1,"records":[],"\u0072ecords":[]}`, `duplicate field "records"`},
		{"null records", withRecords(`null`), `expected module payload records array`},
		{"omitted records", `{"protocol_version":1}`, `missing field "records"`},
		{"envelope alias", `{"PROTOCOL_VERSION":1,"records":[]}`, `unknown field "PROTOCOL_VERSION"`},
		{"envelope alias after exact key", `{"protocol_version":1,"Records":[]}`, `unknown field "Records"`},
		{"duplicate record key", withRecords(`[{"data":"YQ==",` + record[1:] + `]`), `duplicate field "data"`},
		{"record alias", withRecords(`[` + strings.Replace(record, `"module_id"`, `"MODULE_ID"`, 1) + `]`), `unknown field "MODULE_ID"`},
		{"record alias after exact key", withRecords(`[{"Module_ID":"synthetic.module",` + record[1:] + `]`), `unknown field "Module_ID"`},
		{"unknown record key", withRecords(`[{"unknown":true,` + record[1:] + `]`), `unknown field "unknown"`},
		{"invalid record before malformed next record", withRecords(`[{"module_id":"invalid id"},!`), `invalid module payload identity`},
		{"duplicate identity before malformed next record", withRecords(`[` + record + `,` + record + `,!`), `duplicate module payload synthetic.module/synthetic-record`},
		{"trailing content", withRecords(`[]`) + ` {}`, `trailing content`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeInstanceZIP(replaceModuleMember(t, archive, []byte(tc.member)))
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantError)
			}
		})
	}
	for _, tc := range []struct {
		name, member string
		wantCount    int
	}{
		{"canonical empty array", withRecords(`[]`), 0},
		{"records before protocol", `{"records":[` + record + `],"protocol_version":1} `, 1},
		{"escaped field name and empty data", `{"\u0072ecords":[` + strings.Replace(record, `"data":null`, `"data":""`, 1) + `],"protocol_version":1}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := DecodeInstanceZIP(replaceModuleMember(t, archive, []byte(tc.member)))
			if err != nil {
				t.Fatal(err)
			}
			if decoded.Modules == nil || len(decoded.Modules) != tc.wantCount {
				t.Fatalf("got modules %#v, want non-nil slice with %d records", decoded.Modules, tc.wantCount)
			}
		})
	}
}

func TestModulePayloadsCheckQuotasBeforeDecodingLaterRecords(t *testing.T) {
	recordJSON := func(id, data string) string {
		t.Helper()
		record, err := json.Marshal(storage.ModulePayload{
			ModuleID: "synthetic.module", RecordID: id, FormatVersion: 1,
			Data: []byte(data), SHA256: storage.ModulePayloadDigest([]byte(data)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(record)
	}
	first := recordJSON("synthetic-first", "a")
	both := first + `,` + recordJSON("synthetic-second", "bc")
	const prefix = `{"protocol_version":1,"records":[`
	for _, tc := range []struct {
		name, records, wantError string
		maxRecords, maxBytes     int
	}{
		{"record count", first, "too many module payload records", 1, 3},
		{"decoded bytes", both, "module payload exceeds size limit", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, err := decodeModulePayloads(strings.NewReader(prefix+tc.records+`,!`), tc.maxRecords, tc.maxBytes)
			if records != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got records %v and error %v, want error containing %q", records, err, tc.wantError)
			}
		})
	}
	records, err := decodeModulePayloads(strings.NewReader(prefix+both+`]}`), 2, 3)
	if err != nil || len(records) != 2 {
		t.Fatalf("got %d records and error %v at exact record and decoded byte limits", len(records), err)
	}
}

func TestModulePayloadsBoundMemberBeforeDecodingFields(t *testing.T) {
	const records, dataBytes = 2, 128
	const envelope = `{"protocol_version":1,"records":[`
	for _, tc := range []struct{ name, prefix, suffix string }{
		{"payload data", envelope + `{"data":"`, `"}]}`},
		{"record ID", envelope + `{"record_id":"`, `"}]}`},
		{"envelope key", `{"`, `":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const oversized = 1 << 20
			field := strings.NewReader(strings.Repeat("A", oversized))
			reader := io.MultiReader(strings.NewReader(tc.prefix), field, strings.NewReader(tc.suffix))
			decoded, err := decodeModulePayloads(reader, records, dataBytes)
			if consumed := oversized - field.Len(); consumed > 16<<10 {
				t.Errorf("decoder consumed %d bytes of an oversized field", consumed)
			}
			if decoded != nil || err == nil || !strings.Contains(err.Error(), "module ZIP member exceeds size limit") {
				t.Fatalf("got %d records and error %v, want member size error", len(decoded), err)
			}
		})
	}
}

func TestModulePayloadsMemberLimitBoundary(t *testing.T) {
	const envelope = `{"protocol_version":1,"records":[]}`
	const records, dataBytes = 2, 128
	limit := int(modulePayloadMemberLimit(records, dataBytes))
	member := envelope + strings.Repeat(" ", limit-len(envelope))
	decoded, err := decodeModulePayloads(strings.NewReader(member), records, dataBytes)
	if err != nil || decoded == nil || len(decoded) != 0 {
		t.Fatalf("exact member limit: got %v, %v", decoded, err)
	}
	if _, err := decodeModulePayloads(strings.NewReader(member+" "), records, dataBytes); err == nil ||
		!strings.Contains(err.Error(), "module ZIP member exceeds size limit") {
		t.Fatalf("one byte over member limit: got %v", err)
	}
}

func TestModuleZIPRejectsCorruptMember(t *testing.T) {
	const payload = `{"protocol_version":1,"records":[]}`
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	member, err := writer.CreateRaw(&zip.FileHeader{
		Name: "modules.json", Method: zip.Store, CRC32: 1,
		CompressedSize64: uint64(len(payload)), UncompressedSize64: uint64(len(payload)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeInstanceZIP(archive.Bytes()); !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("got %v, want ZIP checksum error", err)
	}
}

func replaceModuleMember(t *testing.T, archive, data []byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, file := range reader.File {
		if file.Name == "modules.json" {
			member, err := writer.Create(file.Name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = member.Write(data); err != nil {
				t.Fatal(err)
			}
		} else if err := writer.Copy(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}
