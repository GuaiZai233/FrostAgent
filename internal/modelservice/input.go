package modelservice

import (
	"encoding/json"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// Only the two open-ended fields can carry consumer code (e.g. MarshalJSON).
// Reject it before a provider can execute it, including in a log or state hash.
// The request remains native; no JSON round trip or recovery of provider panics.
func validChatData(req core.ChatRequest) bool {
	for _, msg := range req.Messages {
		switch msg.Content.(type) {
		case nil, string, []core.ContentPart:
		default:
			// Messages restored from older checkpoints may contain JSON data.
			if !plainData(msg.Content, 0) {
				return false
			}
		}
	}
	for _, tool := range req.Tools {
		if !plainData(tool.Parameters, 0) {
			return false
		}
	}
	return true
}

func plainData(value any, depth int) bool {
	// Bound cyclic Go maps/slices at the same nesting limit as encoding/json.
	if depth > 10000 {
		return false
	}
	switch v := value.(type) {
	case nil, bool, string, json.Number, json.RawMessage, []string, map[string]string,
		int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	case map[string]any:
		for _, item := range v {
			if !plainData(item, depth+1) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !plainData(item, depth+1) {
				return false
			}
		}
	case []map[string]any:
		for _, item := range v {
			if !plainData(item, depth+1) {
				return false
			}
		}
	default:
		return false
	}
	return true
}
