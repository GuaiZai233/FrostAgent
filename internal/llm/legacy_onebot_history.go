package llm

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Old OneBot prompts could contain literal CQ transport, JSON-marshaled
// segments, and raw card bodies wrapped in [json:...] or [xml:...]. Match the
// transport syntax and decode JSON boundaries so nested content is dropped
// without removing the caption around it.
var legacyOneBotTransport = regexp.MustCompile(`\[CQ:(image|mface|record|audio|voice|video|file|forward|node|json|xml|share|contact|music),[A-Za-z0-9_]+=[^\[\]]*\]|\{"type":"(image|mface|record|audio|voice|video|file|forward|node|json|xml|share|contact|music)","data":|\[(json|xml):`)

func stripLegacyOneBotTransport(text string) string {
	match := legacyOneBotTransport.FindStringSubmatchIndex(text)
	if match == nil {
		return text
	}
	var clean strings.Builder
	for match != nil {
		start, end := match[0], match[1]
		clean.WriteString(text[:start])
		var kind string
		switch {
		case match[2] >= 0:
			kind = text[match[2]:match[3]]
		case match[4] >= 0:
			if size := legacyJSONSize(text[start:]); size > 0 {
				kind = text[match[4]:match[5]]
				end = start + size
			}
		case match[6] >= 0:
			if size := legacyJSONSize(text[end:]); size > 0 && end+size < len(text) && text[end+size] == ']' {
				kind = text[match[6]:match[7]]
				end += size + 1
			}
		}
		if kind == "" {
			clean.WriteString(text[start:end])
		} else {
			clean.WriteString(legacyAttachmentPlaceholder(kind))
		}
		text = text[end:]
		match = legacyOneBotTransport.FindStringSubmatchIndex(text)
	}
	clean.WriteString(text)
	return clean.String()
}

func legacyJSONSize(text string) int {
	decoder := json.NewDecoder(strings.NewReader(text))
	var value json.RawMessage
	if decoder.Decode(&value) != nil {
		return 0
	}
	return int(decoder.InputOffset())
}

func legacyAttachmentPlaceholder(kind string) string {
	switch kind {
	case "image", "mface":
		return "[图片]"
	case "record", "audio", "voice":
		return "[语音]"
	case "video":
		return "[视频]"
	case "file":
		return "[文件]"
	case "forward", "node":
		return "[forward]"
	default:
		return "[" + kind + "]"
	}
}

func scrubLegacyOneBotGroupMessage(message *GroupCompactMessage) {
	if message.Role == "user" {
		message.Content = stripLegacyOneBotTransport(message.Content)
		message.raw = stripLegacyOneBotTransport(message.raw)
	}
}
