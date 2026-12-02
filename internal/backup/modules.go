package backup

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// ModulePayloads has a fixed envelope. Payload bytes, including fields unknown
// to this binary, are never decoded or rewritten during a backup round trip.
type ModulePayloads struct {
	ProtocolVersion int                     `json:"protocol_version"`
	Records         []storage.ModulePayload `json:"records"`
}

func modulePayloadMemberLimit(maxRecords, maxTotalBytes int) int64 {
	// Besides base64 data, allow padding per record, up to 384 identifier
	// characters, the digest, keys, JSON escapes and whitespace. The final
	// allowance covers the envelope itself.
	const recordOverhead = 4 << 10
	const envelopeOverhead = 4 << 10
	return int64(base64.StdEncoding.EncodedLen(maxTotalBytes)) + int64(maxRecords)*recordOverhead + envelopeOverhead
}

func decodeModulePayloads(reader io.Reader, maxRecords, maxTotalBytes int) ([]storage.ModulePayload, error) {
	// The JSON decoder can buffer a full token before returning it. Bound its
	// input independently of the ZIP budget and the decoded record quotas.
	limited := &io.LimitedReader{R: reader, N: modulePayloadMemberLimit(maxRecords, maxTotalBytes) + 1}
	records, err := decodeModuleEnvelope(limited, maxRecords, maxTotalBytes)
	if limited.N == 0 {
		return nil, fmt.Errorf("module ZIP member exceeds size limit")
	}
	return records, err
}

func decodeModuleEnvelope(reader io.Reader, maxRecords, maxTotalBytes int) ([]storage.ModulePayload, error) {
	decoder := json.NewDecoder(reader)
	var modules ModulePayloads
	err := decodeModuleObject(decoder, "module payload envelope", func(field string) error {
		switch field {
		case "protocol_version":
			return decoder.Decode(&modules.ProtocolVersion)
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
	switch _, err := decoder.Token(); err {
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

func decodeModuleRecords(decoder *json.Decoder, maxRecords, remainingBytes int) ([]storage.ModulePayload, error) {
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('[') {
		return nil, fmt.Errorf("expected module payload records array")
	}
	records := []storage.ModulePayload{}
	type identity struct{ moduleID, recordID string }
	seen := make(map[identity]struct{})
	for decoder.More() {
		if len(records) >= maxRecords {
			return nil, fmt.Errorf("too many module payload records")
		}
		record, err := decodeModuleRecord(decoder)
		if err != nil {
			return nil, err
		}
		key := identity{record.ModuleID, record.RecordID}
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("duplicate module payload %s/%s", record.ModuleID, record.RecordID)
		}
		if len(record.Data) > remainingBytes {
			return nil, fmt.Errorf("module payload exceeds size limit")
		}
		if err := storage.ValidateModulePayloads([]storage.ModulePayload{record}); err != nil {
			return nil, err
		}
		remainingBytes -= len(record.Data)
		seen[key] = struct{}{}
		records = append(records, record)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return records, nil
}

func decodeModuleRecord(decoder *json.Decoder) (storage.ModulePayload, error) {
	var record storage.ModulePayload
	err := decodeModuleObject(decoder, "module payload record", func(field string) error {
		var value any
		switch field {
		case "module_id":
			value = &record.ModuleID
		case "record_id":
			value = &record.RecordID
		case "format_version":
			value = &record.FormatVersion
		case "data":
			value = &record.Data
		case "sha256":
			value = &record.SHA256
		case "requires_rebind":
			value = &record.RequiresRebind
		default:
			return fmt.Errorf("unknown field %q", field)
		}
		return decoder.Decode(value)
	})
	return record, err
}

func decodeModuleObject(decoder *json.Decoder, name string, decodeField func(string) error) error {
	start, err := decoder.Token()
	if err != nil {
		return err
	}
	if start != json.Delim('{') {
		return fmt.Errorf("expected %s object", name)
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		field, ok := token.(string)
		if !ok {
			return fmt.Errorf("expected a field name in %s", name)
		}
		if _, duplicate := seen[field]; duplicate {
			return fmt.Errorf("duplicate field %q in %s", field, name)
		}
		seen[field] = struct{}{}
		if err := decodeField(field); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}
