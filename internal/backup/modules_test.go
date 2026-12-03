package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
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

const moduleTestRecord = `{"module_id":"synthetic.module","record_id":"first","format_version":1,"data":"YQ==","sha256":"ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb","requires_rebind":false}`

func TestModulePayloadsStopReadingOversizedFields(t *testing.T) {
	const envelope = `{"protocol_version":1,"records":[`
	const sizeError = "exceeds size limit"
	const recordWireLimit = 44_739_246
	for _, tc := range []struct {
		name, prefix, suffix string
		fill                 moduleRepeatByte
		maxBytes             int
		fieldLimit           int64
		wantError            string
	}{
		{"record quota", envelope + `{"data":"`, `"}]}`, 'A', storage.MaxModulePayloadTotalBytes, recordWireLimit, sizeError},
		{"remaining quota", envelope + moduleTestRecord + `,{"data":"`, `"}]}`, 'A', 2, 6, sizeError},
		{"envelope key", `{"`, `":0}`, 'A', 2, 98, sizeError},
		{"record key", envelope + `{"`, `":0}]}`, 'A', 2, 98, sizeError},
		{"module ID", envelope + `{"module_id":"`, `"}]}`, 'A', 2, 770, sizeError},
		{"record ID", envelope + `{"record_id":"`, `"}]}`, 'A', 2, 1538, sizeError},
		{"digest", envelope + `{"sha256":"`, `"}]}`, 'A', 2, 386, sizeError},
		{"protocol", `{"protocol_version":`, `,"records":[]}`, '1', 2, 11, sizeError},
		{"format", envelope + `{"format_version":`, `}]}`, '1', 2, 11, sizeError},
		{"rebind", envelope + `{"requires_rebind":"`, `"}]}`, 'A', 2, 5, sizeError},
		{"compound data", envelope + `{"data":[`, `1]}]}`, ' ', 2, 0, "expected JSON scalar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			length := tc.fieldLimit + 1<<20
			field := &io.LimitedReader{R: tc.fill, N: length}
			reader := io.MultiReader(strings.NewReader(tc.prefix), field, strings.NewReader(tc.suffix))
			decoded, err := decodeModulePayloads(reader, 2, tc.maxBytes)
			if consumed := length - field.N; consumed > tc.fieldLimit+4096 {
				t.Errorf("consumed %d filler bytes for a field limited to %d bytes plus buffer", consumed, tc.fieldLimit)
			}
			if decoded != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %d records and error %.150v, want %q", len(decoded), err, tc.wantError)
			}
		})
	}
}

type moduleRepeatByte byte

func (b moduleRepeatByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestModulePayloadsMatchJSONForValidEnvelopes(t *testing.T) {
	recordJSON := func(data []byte) []byte {
		t.Helper()
		member, err := json.Marshal(ModulePayloads{ProtocolVersion: 1, Records: []storage.ModulePayload{{
			ModuleID: "synthetic.module", RecordID: "synthetic-record", FormatVersion: 2147483647,
			Data: data, SHA256: storage.ModulePayloadDigest(data), RequiresRebind: true,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return member
	}
	canonical := recordJSON([]byte{0xfc, 0x00, 0x41})
	if !bytes.Contains(canonical, []byte(`"data":"/ABB`)) || bytes.Contains(canonical, []byte(`"data":"\/ABB`)) {
		t.Fatalf("module encoder did not use canonical base64 JSON spelling: %s", canonical)
	}
	for _, tc := range []struct {
		name   string
		member func() []byte
	}{
		{"reordered empty envelope", func() []byte { return []byte(" { \t\"records\" : [ \r\n ] , \"protocol_version\" : 1 } \n") }},
		{"nil bytes", func() []byte { return recordJSON(nil) }},
		{"empty bytes", func() []byte { return recordJSON([]byte{}) }},
		{"binary bytes", func() []byte { return recordJSON([]byte{0xff, 0x00, 0x41}) }},
		{"escaped keys and string values", func() []byte {
			return []byte(strings.NewReplacer(
				`"protocol_version"`, `"protocol_version"`,
				`"records"`, `"records"`,
				`"module_id":"synthetic.module"`, `"module_id":"synthetic.module"`,
				`"data":"/wBB"`, `"data":"\/wBB\r\n"`,
			).Replace(string(recordJSON([]byte{0xff, 0x00, 0x41}))))
		}},
		{"maximum record", func() []byte {
			return recordJSON(bytes.Repeat([]byte{0xff, 0x00}, storage.MaxModulePayloadBytes/2))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := tc.member()
			var want ModulePayloads
			if err := json.Unmarshal(member, &want); err != nil {
				t.Fatal(err)
			}
			got, err := decodeModulePayloads(bytes.NewReader(member), 1, storage.MaxModulePayloadBytes)
			if err != nil || !reflect.DeepEqual(got, want.Records) {
				t.Fatalf("got %d records and error %v, want %d records matching encoding/json", len(got), err, len(want.Records))
			}
		})
	}
}

func TestModulePayloadsRejectMalformedFields(t *testing.T) {
	withRecord := func(record string) string { return `{"protocol_version":1,"records":[` + record + `]}` }
	for _, member := range []string{
		``, `[]`,
		`{"protocol_version":01,"records":[]}`,
		`{"protocol_version":"1","records":[]}`,
		`{"protocol_version":1 "records":[]}`,
		`{"protocol_version"=1,"records":[]}`,
		`{"protocol_version":1,"records":[],}`,
		`{"protocol_version":1,"records":{}}`,
		withRecord(moduleTestRecord + `,`),
		withRecord(moduleTestRecord[:len(moduleTestRecord)-1] + `,}`),
		withRecord(strings.Replace(moduleTestRecord, `synthetic.module`, `synthetic\qmodule`, 1)),
		withRecord(strings.Replace(moduleTestRecord, `false`, `null`, 1)),
		withRecord(strings.Replace(moduleTestRecord, `"YQ=="`, `[97]`, 1)),
		withRecord(strings.Replace(moduleTestRecord, `YQ==`, `A===`, 1)),
		withRecord(strings.Replace(moduleTestRecord, `YQ==`, `ÿ`, 1)),
		withRecord(strings.Replace(moduleTestRecord, `YQ==`, "YQ\n==", 1)),
		`{"protocol_version":1,"records":[]} !`,
	} {
		if records, err := decodeModulePayloads(strings.NewReader(member), 2, 128); records != nil || err == nil {
			t.Errorf("unexpectedly decoded %q: %v, %v", member, records, err)
		}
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
