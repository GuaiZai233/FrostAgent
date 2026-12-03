package backup

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// ModulePayloads has a fixed envelope. Payload bytes, including fields unknown
// to this binary, are never decoded or rewritten during a backup round trip.
type ModulePayloads struct {
	ProtocolVersion int                     `json:"protocol_version"`
	Records         []storage.ModulePayload `json:"records"`
}

const (
	// Allow a JSON Unicode escape per ASCII character, plus surrounding quotes.
	moduleKeyJSONBytes      = 6*len("protocol_version") + 2
	moduleIDJSONBytes       = 6*128 + 2
	moduleRecordIDJSONBytes = 6*256 + 2
	moduleDigestJSONBytes   = 6*64 + 2
	moduleIntJSONBytes      = len("-2147483648")
	moduleBoolJSONBytes     = len("false")
	moduleReadBufferSize    = 4 << 10
)

func modulePayloadMemberLimit(maxRecords, maxTotalBytes int) int64 {
	// Besides base64 data, allow per-record padding, metadata, keys, JSON
	// escapes and whitespace. The final allowance covers the envelope itself.
	const recordOverhead = 4 << 10
	const envelopeOverhead = 4 << 10
	return int64(base64.StdEncoding.EncodedLen(maxTotalBytes)) + int64(maxRecords)*recordOverhead + envelopeOverhead
}

func decodeModulePayloads(reader io.Reader, maxRecords, maxTotalBytes int) ([]storage.ModulePayload, error) {
	// Bound the whole member as well as each scalar, including whitespace.
	limited := &io.LimitedReader{R: reader, N: modulePayloadMemberLimit(maxRecords, maxTotalBytes) + 1}
	decoder := moduleJSON{bufio.NewReaderSize(limited, moduleReadBufferSize)}
	records, err := decodeModuleEnvelope(decoder, maxRecords, maxTotalBytes)
	if limited.N == 0 {
		return nil, fmt.Errorf("module ZIP member exceeds size limit")
	}
	return records, err
}

func decodeModuleEnvelope(decoder moduleJSON, maxRecords, maxTotalBytes int) ([]storage.ModulePayload, error) {
	var modules ModulePayloads
	err := decoder.object("module payload envelope", func(field string) error {
		switch field {
		case "protocol_version":
			return decoder.decodeScalar(&modules.ProtocolVersion, moduleIntJSONBytes)
		case "records":
			records, err := decodeModuleRecords(decoder, maxRecords, maxTotalBytes)
			modules.Records = records
			return err
		default:
			return fmt.Errorf("unknown field %q", field)
		}
	})
	if err != nil {
		return nil, err
	}
	// Reading through EOF also checks the ZIP member's size and checksum.
	switch _, err := decoder.next(); err {
	case io.EOF:
	case nil:
		return nil, errTrailingContent
	default:
		return nil, err
	}
	if modules.ProtocolVersion != storage.ModulePayloadProtocol {
		return nil, fmt.Errorf("unsupported module payload protocol %d", modules.ProtocolVersion)
	}
	if modules.Records == nil {
		return nil, fmt.Errorf("missing field %q in module payload envelope", "records")
	}
	return modules.Records, nil
}

func decodeModuleRecords(decoder moduleJSON, maxRecords, remainingBytes int) ([]storage.ModulePayload, error) {
	records := []storage.ModulePayload{}
	type identity struct{ moduleID, recordID string }
	seen := make(map[identity]struct{})
	err := decoder.sequence('[', ']', "module payload records array", func() error {
		if len(records) >= maxRecords {
			return fmt.Errorf("too many module payload records")
		}
		record, err := decodeModuleRecord(decoder, min(remainingBytes, storage.MaxModulePayloadBytes))
		if err != nil {
			return err
		}
		key := identity{record.ModuleID, record.RecordID}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("duplicate module payload %s/%s", record.ModuleID, record.RecordID)
		}
		if err := storage.ValidateModulePayloads([]storage.ModulePayload{record}); err != nil {
			return err
		}
		remainingBytes -= len(record.Data)
		seen[key] = struct{}{}
		records = append(records, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

func decodeModuleRecord(decoder moduleJSON, maxBytes int) (storage.ModulePayload, error) {
	var record storage.ModulePayload
	err := decoder.object("module payload record", func(field string) error {
		switch field {
		case "module_id":
			return decoder.decodeScalar(&record.ModuleID, moduleIDJSONBytes)
		case "record_id":
			return decoder.decodeScalar(&record.RecordID, moduleRecordIDJSONBytes)
		case "format_version":
			return decoder.decodeScalar(&record.FormatVersion, moduleIntJSONBytes)
		case "data":
			data, err := decoder.payload(maxBytes)
			record.Data = data
			return err
		case "sha256":
			return decoder.decodeScalar(&record.SHA256, moduleDigestJSONBytes)
		case "requires_rebind":
			return decoder.decodeScalar(&record.RequiresRebind, moduleBoolJSONBytes)
		default:
			return fmt.Errorf("unknown field %q", field)
		}
	})
	return record, err
}

// moduleJSON reads the delimiters of the fixed envelope and bounds each scalar
// before handing a complete token to the JSON or base64 decoder.
type moduleJSON struct{ *bufio.Reader }

func (r moduleJSON) next() (byte, error) {
	for {
		b, err := r.ReadByte()
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b, err
		}
	}
}

func (r moduleJSON) sequence(open, close byte, name string, decodeItem func() error) error {
	b, err := r.next()
	if err != nil {
		return err
	}
	if b != open {
		return fmt.Errorf("expected %s", name)
	}
	b, err = r.next()
	if err != nil || b == close {
		return err
	}
	if err := r.UnreadByte(); err != nil {
		return err
	}
	for {
		if err := decodeItem(); err != nil {
			return err
		}
		b, err := r.next()
		if err != nil || b == close {
			return err
		}
		if b != ',' {
			return fmt.Errorf("expected ',' or %q in %s", close, name)
		}
	}
}

func (r moduleJSON) object(name string, decodeField func(string) error) error {
	seen := make(map[string]struct{})
	return r.sequence('{', '}', name+" object", func() error {
		raw, err := r.scalar(moduleKeyJSONBytes)
		if err != nil {
			return err
		}
		if raw[0] != '"' {
			return fmt.Errorf("expected a field name in %s", name)
		}
		var field string
		if err := json.Unmarshal(raw, &field); err != nil {
			return err
		}
		if _, duplicate := seen[field]; duplicate {
			return fmt.Errorf("duplicate field %q in %s", field, name)
		}
		seen[field] = struct{}{}
		b, err := r.next()
		if err != nil {
			return err
		}
		if b != ':' {
			return fmt.Errorf("expected ':' after field %q in %s", field, name)
		}
		return decodeField(field)
	})
}

var errModuleScalarSize = errors.New("module JSON scalar exceeds size limit")

func (r moduleJSON) decodeScalar(value any, limit int) error {
	raw, err := r.scalar(limit)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("unexpected null module JSON field")
	}
	return json.Unmarshal(raw, value)
}

func (r moduleJSON) scalar(limit int) ([]byte, error) {
	start, err := r.next()
	if err != nil {
		return nil, err
	}
	raw := []byte{start}
	switch start {
	case '"':
		escaped := false
		for len(raw) < limit {
			b, err := r.ReadByte()
			if err != nil {
				return nil, err
			}
			if b < ' ' {
				return nil, fmt.Errorf("invalid control character in module JSON string")
			}
			raw = append(raw, b)
			if b == '"' && !escaped {
				return raw, nil
			}
			escaped = b == '\\' && !escaped
		}
		return nil, errModuleScalarSize
	case 'n', 't', 'f', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		for {
			peek, err := r.Peek(1)
			if err == io.EOF {
				return raw, nil
			}
			if err != nil {
				return nil, err
			}
			switch peek[0] {
			case ' ', '\t', '\r', '\n', ',', '}', ']', ':':
				return raw, nil
			}
			if len(raw) >= limit {
				return nil, errModuleScalarSize
			}
			b, _ := r.ReadByte() // Peek already buffered this byte.
			raw = append(raw, b)
		}
	default:
		return nil, fmt.Errorf("expected JSON scalar")
	}
}

func (r moduleJSON) payload(limit int) ([]byte, error) {
	encoding := base64.StdEncoding
	// Base64 uses its canonical wire budget, including quotes and padding.
	// JSON escapes may fit within that budget, and null represents nil data.
	raw, err := r.scalar(max(len("null"), encoding.EncodedLen(limit)+2))
	if err == errModuleScalarSize {
		return nil, fmt.Errorf("module payload exceeds size limit; payload_base64 must use canonical JSON/base64 spelling")
	}
	if err != nil {
		return nil, err
	}
	if bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] != '"' {
		return nil, fmt.Errorf("expected base64 module payload string")
	}
	encoded := raw[1 : len(raw)-1]
	if bytes.IndexByte(encoded, '\\') >= 0 {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		encoded = encoded[:copy(encoded, value)]
		// The standard base64 decoder ignores line breaks.
		encoded = slices.DeleteFunc(encoded, func(b byte) bool { return b == '\r' || b == '\n' })
	}
	// Padding means multiple decoded sizes can share one encoded size.
	if base64.RawStdEncoding.DecodedLen(len(bytes.TrimRight(encoded, "="))) > limit {
		return nil, fmt.Errorf("module payload exceeds size limit")
	}
	return encoding.AppendDecode([]byte{}, encoded)
}
