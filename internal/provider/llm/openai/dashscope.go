package openai

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

// Match a single workspace ID label on the regions listed in the DashScope Chat Completions API reference.
var dashScopeWorkspaceHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.(ap-southeast-1|cn-beijing|us-east-1|eu-central-1|ap-northeast-1|cn-hongkong)\.maas\.aliyuncs\.com$`)

func isDashScopeOmni(endpoint, model string) bool {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	switch host {
	case "dashscope.aliyuncs.com", "dashscope-intl.aliyuncs.com", "dashscope-us.aliyuncs.com":
	default:
		if !dashScopeWorkspaceHost.MatchString(host) {
			return false
		}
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
