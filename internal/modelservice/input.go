package modelservice

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func prepareChat(workload Workload, req *core.ChatRequest) bool {
	return workload != "" && workload != WorkloadEmbedding && prepareChatData(req)
}

// A forwarding adapter has access to the caller's slices and nested maps. Keep
// the exact typed input used for pricing separate, including native signatures
// and large schema numbers. Only call this after prepareChatData succeeds.
func copyChatInput(req core.ChatRequest) *core.ChatRequest {
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		m := &req.Messages[i]
		m.ToolCalls = slices.Clone(m.ToolCalls)
		if m.ProviderState != nil {
			state := *m.ProviderState
			state.Content = slices.Clone(state.Content)
			m.ProviderState = &state
		}
		if parts, ok := m.Content.([]core.ContentPart); ok {
			parts = slices.Clone(parts)
			for j, part := range parts {
				if part.ImageURL != nil {
					parts[j].ImageURL = new(*part.ImageURL)
				}
				if part.InputAudio != nil {
					parts[j].InputAudio = new(*part.InputAudio)
				}
				if part.VideoURL != nil {
					parts[j].VideoURL = new(*part.VideoURL)
				}
			}
			m.Content = parts
		}
	}
	req.Tools = slices.Clone(req.Tools)
	for i := range req.Tools {
		req.Tools[i].Parameters = copySchema(req.Tools[i].Parameters)
	}
	return &req
}

func copySchema(m map[string]any) map[string]any {
	out := maps.Clone(m)
	for key, value := range m {
		out[key] = copySchemaValue(value)
	}
	return out
}

func copySchemaValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return copySchema(v)
	case []any:
		out := slices.Clone(v)
		for i, item := range v {
			out[i] = copySchemaValue(item)
		}
		return out
	case []map[string]any:
		out := slices.Clone(v)
		for i, item := range v {
			out[i] = copySchema(item)
		}
		return out
	case map[string]string:
		return maps.Clone(v)
	case []string:
		return slices.Clone(v)
	case json.RawMessage:
		return slices.Clone(v)
	default:
		return value
	}
}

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
