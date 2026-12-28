package modelservice

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// Check both open-ended fields before any provider can execute consumer code
// through a custom marshaler. Only legacy JSON content needs conversion. All
// providers must see typed media for protocol checks and request log redaction.
func prepareChatData(req *core.ChatRequest) bool {
	copied := false
	for i, msg := range req.Messages {
		switch msg.Content.(type) {
		case nil, string, []core.ContentPart:
			continue
		}
		if !plainData(msg.Content, 0) {
			return false
		}
		body, err := json.Marshal(msg.Content)
		if err != nil {
			return false
		}
		var content any
		switch body[0] {
		case '"':
			var text string
			if json.Unmarshal(body, &text) != nil {
				return false
			}
			content = text
		case '[':
			var parts []core.ContentPart
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if dec.Decode(&parts) != nil {
				return false
			}
			for _, part := range parts {
				switch {
				case part.Type == "text", part.Type == "image_url" && part.ImageURL != nil,
					part.Type == "input_audio" && part.InputAudio != nil, part.Type == "video_url" && part.VideoURL != nil:
				default:
					return false
				}
			}
			content = parts
		case 'n': // JSON null
		default:
			return false
		}
		if !copied {
			req.Messages = slices.Clone(req.Messages)
			copied = true
		}
		req.Messages[i].Content = content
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

// LimitMemoryChat preserves the input budget for extraction and reflection.
func LimitMemoryChat(req core.ChatRequest, maxInput int) (core.ChatRequest, error) {
	if maxInput <= 0 {
		return req, nil
	}
	if req.MaxTokens < 0 || req.MaxTokens >= maxInput-128 {
		return req, ErrInputTooLong
	}
	budget := maxInput - req.MaxTokens - 128
	messages := append([]core.ChatMessage(nil), req.Messages...)
	for i := range messages {
		text, ok := messages[i].Content.(string)
		// LimitInput treats a zero limit as unbounded, not exhausted.
		if !ok || budget <= 0 {
			return req, ErrInputTooLong
		}
		text = core.LimitInput(text, budget)
		if text == "" {
			return req, ErrInputTooLong
		}
		messages[i].Content = text
		budget -= len(text)
	}
	req.Messages = messages
	return req, nil
}
