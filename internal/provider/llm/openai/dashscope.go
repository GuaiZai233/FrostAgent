package openai

import (
	"net/url"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func isDashScopeOmni(endpoint, model string) bool {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "dashscope.aliyuncs.com", "dashscope-intl.aliyuncs.com", "dashscope-us.aliyuncs.com":
	default:
		return false
	}
	family, variant, ok := strings.Cut(strings.ToLower(model), "-omni")
	if !ok || (variant != "" && !strings.HasPrefix(variant, "-")) {
		return false
	}
	switch family {
	case "qwen", "qwen2.5", "qwen3", "qwen3.5":
		return true
	}
	return false
}

// dashScopeAudioContent adapts the wire payload without modifying the request
// shared by logging, conversation history or other upstream calls.
func dashScopeAudioContent(content any) any {
	parts, ok := content.([]core.ContentPart)
	if !ok {
		return content
	}
	var converted []core.ContentPart
	for i, part := range parts {
		audio := part.InputAudio
		if part.Type != string(core.ContentPartTypeAudio) || audio == nil || audio.Data == "" || strings.HasPrefix(audio.Data, "data:") {
			continue
		}
		if converted == nil {
			converted = slices.Clone(parts)
		}
		copyAudio := *audio
		copyAudio.Data = "data:;base64," + audio.Data
		converted[i].InputAudio = &copyAudio
	}
	if converted != nil {
		return converted
	}
	return content
}
