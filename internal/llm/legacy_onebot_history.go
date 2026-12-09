package llm

import (
	"encoding/json"
	"encoding/xml"
	"regexp"
	"strings"
)

const legacyOneBotKinds = `image|mface|record|audio|voice|video|file|forward|node|json|xml|share|contact|music`

// Match candidate transport records. Decode JSON boundaries before replacing
// records so brackets in a nested payload cannot consume the surrounding text.
var legacyOneBotTransport = regexp.MustCompile(
	`\[CQ:(` + legacyOneBotKinds + `),([A-Za-z0-9_]+=[^\[\]]*)\]` +
		`|\{"type":"(` + legacyOneBotKinds + `)","data":` +
		`|\[(json|xml):` +
		`|\[文件:[ \t]*(?i:data:[^\[\]\r\n,]*;base64,|base64://)[A-Za-z0-9+/=\r\n]+\]` +
		`|\[文件:[ \t]*(?i:data:|[a-z][a-z0-9+.-]*://)(?:[^\[\]\r\n]|\[[^\[\]\r\n]*\])+\]`,
)

func stripLegacyOneBotTransport(text string) string {
	var clean strings.Builder
	for {
		match := legacyOneBotTransport.FindStringSubmatchIndex(text)
		if match == nil {
			if clean.Len() == 0 {
				return text
			}
			clean.WriteString(text)
			return clean.String()
		}
		start, end := match[0], match[1]
		clean.WriteString(text[:start])
		var replacement string
		switch {
		case match[2] >= 0:
			kind, params := text[match[2]:match[3]], text[match[4]:match[5]]
			for param := range strings.SplitSeq(params, ",") {
				key, value, _ := strings.Cut(param, "=")
				if value != "" && legacyTransportField(kind, key) {
					replacement = legacyAttachmentPlaceholder(kind)
					break
				}
			}
		case match[6] >= 0:
			kind := text[match[6]:match[7]]
			var segment struct{ Data map[string]any }
			if size := decodeLegacyJSON(text[start:], &segment); size > 0 {
				end = start + size
				for key := range segment.Data {
					if legacyTransportField(kind, key) {
						replacement = legacyAttachmentPlaceholder(kind)
						break
					}
				}
				if replacement != "" && (kind == "share" || kind == "music") {
					replacement = legacyCardDisplay(kind, segment.Data["title"], segment.Data["content"])
				}
			}
		case match[8] >= 0:
			kind := text[match[8]:match[9]]
			var body any
			if size := decodeLegacyJSON(text[end:], &body); size > 0 && end+size < len(text) && text[end+size] == ']' {
				replacement = legacyRichCardDisplay(kind, body)
				end += size + 1
			}
		default:
			replacement = "[文件]"
		}
		if replacement == "" {
			replacement = text[start:end]
		}
		clean.WriteString(replacement)
		text = text[end:]
	}
}

func decodeLegacyJSON(text string, value any) int {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(value) != nil {
		return 0
	}
	return int(decoder.InputOffset())
}

func legacyTransportField(kind, key string) bool {
	switch kind {
	case "image", "mface", "record", "audio", "voice", "video", "file":
		return key == "file" || key == "url" || key == "path" || key == "base64" || key == "file_id" || key == "emoji_id" || key == "emojiId"
	case "forward", "node":
		switch key {
		case "id", "content", "message_id", "file", "url", "path", "base64", "file_id":
			return true
		}
		return false
	case "json", "xml":
		return key == "data"
	case "share", "music":
		return key == "url" || key == "image" || key == "audio"
	case "contact":
		return key == "id"
	default:
		return false
	}
}

func legacyRichCardDisplay(kind string, body any) string {
	// These scalars cannot contain transport data. Keep the original spelling.
	switch body.(type) {
	case nil, bool, json.Number:
		return ""
	}
	encoded, _ := body.(string)
	if kind == "xml" {
		var card struct {
			XMLName   xml.Name `xml:"msg"`
			Titles    []string `xml:"item>title"`
			Summaries []string `xml:"item>summary"`
		}
		if xml.Unmarshal([]byte(encoded), &card) != nil {
			return legacyAttachmentPlaceholder(kind)
		}
		var fields []any
		for _, value := range append(card.Titles, card.Summaries...) {
			fields = append(fields, value)
		}
		return legacyCardDisplay(kind, fields...)
	}
	card, _ := body.(map[string]any)
	if encoded != "" && json.Unmarshal([]byte(encoded), &card) != nil {
		return legacyAttachmentPlaceholder(kind)
	}
	meta, _ := card["meta"].(map[string]any)
	for _, name := range []string{"news", "detail", "music", "contact"} {
		if detail, ok := meta[name].(map[string]any); ok {
			return legacyCardDisplay(kind, detail["title"], detail["desc"])
		}
	}
	if app, ok := card["app"].(string); ok && app != "" && meta != nil {
		return legacyCardDisplay(kind, card["prompt"], card["title"], card["desc"])
	}
	for _, key := range []string{"preview", "image", "audio", "jumpUrl", "musicUrl"} {
		if source, ok := card[key].(string); ok && legacyCardSource.MatchString(source) {
			return legacyCardDisplay(kind, card["prompt"], card["title"], card["desc"])
		}
	}
	return legacyAttachmentPlaceholder(kind)
}

var legacyCardSource = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://|\bdata:[^\s,]*,`)

func legacyCardDisplay(kind string, values ...any) string {
	var fields []string
	for _, value := range values {
		text, _ := value.(string)
		text = strings.TrimSpace(text)
		if text != "" && !legacyCardSource.MatchString(text) && !legacyOneBotTransport.MatchString(text) {
			fields = append(fields, text)
		}
	}
	if len(fields) == 0 {
		return legacyAttachmentPlaceholder(kind)
	}
	return "[" + kind + ": " + strings.Join(fields, " | ") + "]"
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
